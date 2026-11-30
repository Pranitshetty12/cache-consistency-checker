# Progress

## Done
M1 to M8. v0.1 and v1.0 are tagged. Evaluation in docs/EVALUATION.md (run on v0.1). Both reviews' findings are fixed.

## Next
Nothing required. Ideas that were not built are in question 20 of docs/INTERVIEW.md.

## Commands
See README.md. Evaluation: `gh workflow run eval -f set=dev` (or heldout, library); tables:
`bash scripts/tables.sh`.

## Open problems
- On the development machine Go could not open its own source files after a while ("Insufficient system
  resources", Windows ran out of kernel resources). Compiling and testing moved to GitHub Actions.
