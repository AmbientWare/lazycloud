---
name: writing
description: Write plain, short prose that reads as written by a person. Use for everything a person reads, comments and error messages included.
metadata:
  managed-by: lazycloud stack
---

# Writing

Write so a tired reader understands on the first read.

- Cut every word that does no work.
- Write the real name of the file, flag, command or symbol, not a
  description of it.
- Don't invent jargon. Say what a named pattern means the first time.
- Be specific. Not "schema changes can cause issues" but "a column rename
  fails the build".
- When a rule makes a sentence worse, fix the sentence another way.

Run every finished text against [unslop](references/unslop.md).

## One document, one job

- **Tutorial.** The reader learns by doing. Every step produces a result
  they can see, and you say what they should see.
- **How-to.** Steps to a goal for someone who knows the basics. Action
  only, named for the task.
- **Reference.** Facts for lookup. Dry, complete, shaped like the thing it
  describes.
- **Explanation.** One topic and why it is the way it is. Opinion belongs
  here and nowhere else.

Split a document that mixes these, and link the parts.

## Sentences

- Address the reader as "you", in the present tense, and say who does what.
- Instructions are commands. The condition or warning comes before the
  step it guards.
- One instruction per sentence.
- Each word has one meaning, everywhere.
- Every "it" and "this" points at one obvious thing.
- No semicolons, idioms or metaphors.
- Numbered lists for sequences, bullets for the rest, and headings that
  carry the point.

## Comments

Code says what it does. Only these comments stay:

- A license header.
- Behavior forced by something you can't change, such as a dependency or a
  protocol, that would surprise a reader.
- A doc comment that defines a public contract.
- A link to the issue or decision behind a constraint the code can't
  express.
- A lint or type suppression with its reason, and only when the rule is
  wrong for that line.

Delete the rest. When a comment explains confusing code you own, fix the
code with a better name, a smaller function or a type. A comment that says
"do not remove" marks a rule that should be a test or a type.

## Messages people see

- An error message says what happened, to what, and what to do next.
- Link logs and tables instead of pasting them.
