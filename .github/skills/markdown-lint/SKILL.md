---
name: markdown-lint
description: "Lint and format Markdown files with markdownlint-cli2 and, where the repository uses it, markdown-table-formatter. Use when checking or fixing Markdown formatting, table alignment, or markdownlint rule violations after editing .md files."
argument-hint: "Optional: the path(s) or glob of Markdown files to lint, or leave blank to lint files you changed"
user-invocable: true
---

<!--
  This file is synced from the radius-project/.github repository.
  DO NOT EDIT MANUALLY - changes will be overwritten by the next sync.
  Source: https://github.com/radius-project/.github
-->

# Lint Markdown

Check and fix Markdown formatting with the repository's own Markdown tooling, whichever task runner or package manager it uses.

## Overview

- **`markdownlint-cli2`** applies the rules in [`.github/linters/.markdownlint-cli2.yaml`](../../linters/.markdownlint-cli2.yaml), which extends [`.github/linters/.markdownlint.yml`](../../linters/.markdownlint.yml). Both files are synced from `radius-project/.github`. The tool honors the `ignores` and `gitignore` settings in that config, so `node_modules`, `.git` and build output are skipped automatically.
- **`markdown-table-formatter`** normalizes table alignment and padding. It is optional: use it only when the repository does (for example, it is a dev dependency or its Markdown lint entry point runs it). It has no config file, accepts only CLI flags (`--check`, `--columnpadding`, `--verbose`) and does **not** read `.gitignore`, so scope it to specific files or directories rather than the whole tree.

## Choose the entry point

Use the first entry point that exists in the repository. Read it before running it, because some entry points fix files instead of only checking them.

1. **Package script:** a Markdown lint script in the root `package.json`, such as `lint:md` and `lint:md:fix`. Run it with the package manager pinned by the `packageManager` field, after installing dependencies with that package manager's frozen-lockfile install.
2. **Taskfile:** a Markdown task such as `task md:lint:check` (check) or `task md:lint` (fix). Run `task --list` to see the available tasks.
3. **Makefile:** a Markdown lint target. Run `make help` or read the `Makefile` to find it.
4. **Fallback:** run `markdownlint-cli2` directly with the shared config:

   ```bash
   npx markdownlint-cli2 "<glob-or-paths>" --config .github/linters/.markdownlint-cli2.yaml
   ```

   When the repository has `markdownlint-cli2` installed as a dev dependency, run it through the repository's package manager instead of `npx` so the pinned version is used.

## Procedure

### Step 1: Determine the scope

Prefer linting only the files you changed instead of the entire repository.

- For changed files: `git diff --name-only --diff-filter=d HEAD -- '*.md'`
- For a directory: use a glob such as `"docs/**/*.md"`.
- Avoid passing `"./**/*.md"` to `markdown-table-formatter`; it traverses `node_modules` because it does not respect `.gitignore`.
- Exclude files with the `This file is synced from the radius-project/.github repository.` header from the table formatter's scope, even when they appear in the changed-file list. Never run `markdown-table-formatter` in check or fix mode on them: its table style differs from the central source, and consumers must preserve the synced bytes. This includes this skill and the synced PR template. Report any needed changes upstream instead of editing these files locally.

Repository entry points often lint the whole tree. Pass the changed files to the entry point when it accepts paths; otherwise use the direct commands below with the narrower scope while iterating. Use an entry point for a final check only if its table formatter excludes synced files; otherwise keep using the direct, filtered commands.

### Step 2: Check (read-only)

Run the check form of the entry point. With the direct commands, replace `<glob-or-paths>` with the scope from Step 1:

```bash
# Check markdownlint rules
npx markdownlint-cli2 "<glob-or-paths>" --config .github/linters/.markdownlint-cli2.yaml

# Check table formatting, only when the repository uses markdown-table-formatter
npx markdown-table-formatter "<glob-or-paths>" --check
```

### Step 3: Fix

Apply automatic fixes only to repository-owned files, never to files with the synced-from header, then re-run Step 2 to confirm a clean result:

```bash
# Auto-fix markdownlint violations where possible
npx markdownlint-cli2 "<glob-or-paths>" --config .github/linters/.markdownlint-cli2.yaml --fix

# Reformat tables in place, only when the repository uses markdown-table-formatter
npx markdown-table-formatter "<glob-or-paths>"
```

### Step 4: Check for hard-wrapped prose (manual)

The tools **cannot** catch hard-wrapped prose. The line-length rule (MD013) is intentionally disabled, and markdownlint has no rule for the inverse problem: a paragraph split across several lines. This convention is enforced by review, not by tooling.

The convention (see [`.github/instructions/markdown.instructions.md`](../../instructions/markdown.instructions.md)) is: **write each paragraph as a single long line.** Do not insert manual line breaks inside a paragraph, a list item's text or a blockquote.

To check, scan each changed file for two or more consecutive non-blank prose lines that belong to the same paragraph, for example:

```markdown
<!-- Wrong: hard-wrapped -->

This paragraph has been split across
two lines, which creates noisy diffs.

<!-- Right: one line per paragraph -->

This paragraph is a single long line, which reflows cleanly in editors and produces clean diffs.
```

When you find one, join the lines into a single line. This applies to paragraphs, list item text and blockquote (`>`) content. It does **not** apply to fenced code blocks, tables or `<!-- ... -->` comment blocks, which may span multiple lines.

### Step 5: Resolve remaining issues

Not every markdownlint rule is auto-fixable. For violations that remain after Step 3, edit the Markdown manually following the rule messages. Do not hard-wrap prose to satisfy a line length, and do not change the synced lint configuration to silence a finding in one repository.

### Step 6: Report the result

Summarize which entry point and scope you used, what was fixed automatically and any violations that need manual attention.

## Quick Reference

| Goal                        | Command                                                                                 |
| --------------------------- | --------------------------------------------------------------------------------------- |
| List changed Markdown files | `git diff --name-only --diff-filter=d HEAD -- '*.md'`                                   |
| Check markdownlint rules    | `npx markdownlint-cli2 "<glob>" --config .github/linters/.markdownlint-cli2.yaml`       |
| Fix markdownlint rules      | `npx markdownlint-cli2 "<glob>" --config .github/linters/.markdownlint-cli2.yaml --fix` |
| Check table formatting      | `npx markdown-table-formatter "<glob>" --check`                                         |
| Fix table formatting        | `npx markdown-table-formatter "<glob>"`                                                 |
