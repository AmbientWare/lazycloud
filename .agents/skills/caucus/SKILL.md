---
name: caucus
description: Convene three independent Claude delegates to review or judge a piece of work, each from a different seat, then act on what they find and re-review until they are satisfied. Use when the user says "caucus" or "council", or asks for a panel, a second opinion from several reviewers, or judges for code, a design, a document or marketing content.
---

# Caucus

A Claude-only form of the `council` skill in t3dotgg/tstack (MIT). That skill gets three views
by asking a model from each of three providers. Here every delegate is Claude, so the three
views come from three seats: each delegate judges from one named point of view, on its own, and
does not see the others' answers or your opinion of the work.

## Before convening

Fix what you already know is wrong and run the relevant checks. The caucus reviews your best
current version; do not spend a round on problems you could have named yourself. If the user
wants the work thrown out and rethought, skip this.

## Seats

Three delegates, started in parallel as fresh subagents (not forks: a fork carries your
conclusions). If the user or another skill names the seats, use those: the `ad-judge` skill
defines the three for a video ad. Otherwise choose three views that would disagree usefully about
this work, and say what each is accountable for. For code: correctness (does it do what it
claims, under failure and concurrency), design (is this the simplest shape that fits the
codebase's rules), and the operator or user (what breaks for the person who runs or calls it).

Give each delegate:

- the request and the work itself: paths to read, not your summary of them;
- its seat: whose view it holds and what it is accountable for;
- the evidence it may rely on and what it cannot observe;
- what to return: a score out of 10, findings ordered by how much they matter, each with where
  it is and what would fix it, and what it would not change;
- read-only: a delegate reviews, it does not edit.

Do not tell a delegate what you think of the work, what the other seats are finding, or what
score you expect. If you cannot start three delegates, say so instead of filling a seat yourself.

## While they work

Do not wait idle on the first result. Check each finding against the work as it arrives: a
delegate can be wrong, and a finding you cannot confirm is not a finding. Do not edit files a
delegate is still reading.

## After a round

Report the scores, the findings all three share, the findings only one raised, and where they
disagree. A disagreement between seats is information; say which side you take and why, and do
not average it away.

Make the changes you agree with, then convene a fresh round on the result: new delegates, same
seats. A full review pass is one round. Stop when every delegate is satisfied, or when a round
brings back nothing you agree needs changing. Three rounds without that is a sign the brief is
wrong: stop and ask the user.

Keep scope still. A caucus always has one more idea; your job is to take the findings that make
this piece of work do its job and decline the rest, saying which you declined.

Record the rounds where the work's record lives (a PR description, a spot's `NOTES.md`), or in
the final reply if it has none:

```markdown
## Caucus

Rounds: 2

| Seat | Round 1 | Round 2 |
| --- | --- | --- |
| Developer in the audience | 6/10 | 8/10 |
| Performance marketer | 7/10 | 9/10 |
| Editor | 5/10 | 8/10 |
```

If a delegate gives no score, write `no score`. Do not invent one.

## What it is worth

Three delegates of one model share that model's blind spots. A caucus catches what one reviewer
misses and what the author is too close to see; it does not replace the person whose work or
taste it is. Scores are the model grading its own kind of work: use them to compare rounds and
versions, not as proof the work is good.
