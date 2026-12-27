---
name: tdd
description: "Fix a bug test first. Use when the user asks for TDD, a failing test or a regression test."
disable-model-invocation: true
---

# Test-first bug fix

Reproduce the bug in the smallest test at the owner's entry point, see it fail for the intended reason, fix the bug, then see it pass. A test that passes before the fix, or fails for another reason, is wrong: correct it before touching the code.

If a test would need heavy setup, mocks, timing or outside services, use the closest check you can run instead. No test beats a bad one.

Report the failure you saw before the fix and the pass after it. If you never saw it fail, say so.

Adapted from [pstack](https://github.com/cursor/plugins/tree/main/pstack) under the MIT license in [no-comments](../no-comments/LICENSE).
