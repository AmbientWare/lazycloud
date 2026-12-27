---
name: blast-radius
description: "Find what a change could break beyond its diff, and prove the fact its safety depends on by running code. Use for 'blast radius of X', 'what could this break', or a small diff you don't trust."
disable-model-invocation: true
---

# Blast radius

Most risky-looking changes are safe because of one fact. Find that fact and prove it with a script or test that runs the real code. Pointing at a line is weaker, and a convincing writeup proves nothing.

Look where a search for callers stops: the source and pinned version of a library the change calls, the order things run in at shutdown and teardown, stored rows and wire formats, other languages reading the same bytes, older agents or clients still running, and code several calls downstream.

Report what changed, the fact and its proof (or "unproven"), each confirmed risk with `file:line` and how to check it, what you checked and cleared, and the cheapest test that would catch the real failure.

Adapted from [pstack](https://github.com/cursor/plugins/tree/main/pstack) under the MIT license in [no-comments](../no-comments/LICENSE).
