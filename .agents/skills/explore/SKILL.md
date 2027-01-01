---
name: explore
description: Answer an open product or design question by giving several agents the user's own question, ideas and raw facts, having each answer it independently, then checking and comparing the answers. Use when the user has a goal and some ideas but isn't sure of the best solution, asks for unbiased or independent answers, or says "explore" about a product idea. To judge a finished piece of work or a chosen plan, use caucus.
---

# Explore

The user knows what the product should do for people and has some ideas, but not which solution is best. They want independent answers to their question, checked and laid side by side so they can choose. Your own favourite is one more opinion, and it comes last.

Several agents cost far more than one answer. If one lookup or one measurement would settle the question, do that and say so.

## Gather the facts

Start from the real case behind the idea: who wants it, what they do today, what they use, what they pay and what it costs us. Measure it where you can. An answer built on a guess about usage or cost is usually wrong, and every agent will repeat the guess. Use every record there is rather than a handful, and keep the count beside each number.

Ask the user only for what the facts can't tell you and the answer depends on.

## Write the question

Put one file outside the repository that every agent reads:

- the goal and the limits, such as cost, data loss or how long a person waits
- the user's ideas and questions in their own words, all of them, including ones you have argued against
- raw measurements with their source, date and sample size, saying so where one of those is unknown
- what nobody has measured
- what exists today, as pointers to code and docs

Leave out your drafts, your recommendation, what you ruled out and any conclusion you drew from a number. "It uses 150 MB of its 2 GB" is a fact; "it is oversized" is your opinion. An agent that sees your answer grades it instead of finding its own. If a draft sits where agents will look, move it first and tell the user where it went. Leave out names and secrets too.

Read the file once as someone who disagrees with you. If they could tell what you prefer, rewrite it.

## Ask

Start three fresh agents in parallel with the same prompt. Forks carry your conclusions, and assigned roles decide what each one will find. Tell them:

- nothing is decided, and others are answering separately
- to weigh each of the user's ideas on its merits, combinations of them, and ideas nobody raised
- to check outside software and prices at the source or by running them, since memory goes out of date
- what they may touch: the repository is read only, experiments go in a temporary directory they clean up, production and cloud accounts are off limits, and nothing about our project or customers goes into a web search
- not to start agents of their own

Ask each for what it would build and why, a verdict on every idea, what it costs the user and us at a few realistic sizes, what happens when it fails, what it gives up, what would change its mind, and which claims it confirmed and which it inferred.

While they work, don't send them hints or tell the user what they will say.

## Check and compare

Test the claims the choice rests on yourself: read the code, run the software, redo the arithmetic. Agreement is not proof, because the agents share a model and the same facts file. Where they disagree, find the fact that separates them and measure it if you can.

If an answer shows the facts were wrong or a limit was missing, fix the file and ask new agents. Otherwise one round is enough.

## Report

Give the user, in plain words:

- what each agent would build, one line each
- a verdict on each of the user's ideas, and who disagreed
- what you tested and what it changed, including anything you told them earlier that turned out wrong
- your own view, marked as yours
- the choice that is theirs to make

Stop there. Planning or building starts when the user picks, and `caucus` can judge the plan that follows.
