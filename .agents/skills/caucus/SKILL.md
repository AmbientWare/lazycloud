---
name: caucus
description: Convene three independent delegates to judge a piece of work from different seats, act on what they find and repeat until they are satisfied. Use when the user says "caucus" or "council", or asks for a panel, several reviewers or judges.
---

# Caucus

Fix what you already know is wrong and run the checks first; the caucus judges your best version.

Start three fresh subagents in parallel, not forks, which carry your conclusions. Use the seats the user names, or three views that would disagree usefully. For code: correctness under failure and concurrency, the simplest design that fits the repo's rules, and the person who runs or calls it.

Give each one the request, paths to the work, its seat and what it answers for, and what it cannot observe. Ask for a score out of 10, findings in order of importance with where and what would fix each, and what it would keep. Delegates are read-only. Don't tell them your opinion, the other seats' findings or the score you expect. If you can't start three, say so rather than filling a seat yourself.

Confirm each finding against the work before acting on it, and don't edit files a delegate is still reading. Make the changes you agree with, decline ideas that widen the scope, then run a new round with new delegates in the same seats. Stop when all are satisfied or a round brings nothing you agree with. After three rounds without that, ask the user.

Report the scores per seat and round, what all three found, where they disagreed and which side you took, and what you declined. Put it in the PR description if there is one. Scores compare rounds; they don't prove the work is good.

Adapted from the `council` skill in t3dotgg/tstack under the MIT license beside this file.
