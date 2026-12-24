---
name: ship-change
description: How to take a code change from branch to verified deploy. Use before you review, open a pull request, merge or deploy.
---

# Ship a change

1. Work on a branch in its own worktree: `agentflow worktree new <branch>`.
2. Run the tests for what you touched while you edit.
3. Have a different agent review the diff: `agentflow codex --protocol fix --write` if Claude wrote it, `agentflow claude` if another agent did. Check every fix it makes.
4. Run the repository's full gate once, then open the pull request with `agentflow pr open`.
5. Merge on the person's go with `agentflow pr merge`, then prove the deploy with `agentflow ship verify`.
6. Remove the worktree: `agentflow worktree done <branch>`.

The agentctl repository's AGENTS.md has the full version of this flow.
