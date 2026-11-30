# Progress

## Done
M1 to M7. v0.1 is tagged. Evaluation finished (docs/EVALUATION.md). M8: docs written, final review running.

## Next
Fix the findings of the final review, update screenshots if the UI changes, merge, wait for CI on main,
tag v1.0.

## Commands
See README.md. Evaluation: `gh workflow run eval -f set=dev` (or heldout, library); tables:
`bash scripts/tables.sh`.

## Open problems
- On the development machine Go could not open its own source files after a while ("Insufficient system
  resources", Windows ran out of kernel resources). Compiling and testing moved to GitHub Actions.
