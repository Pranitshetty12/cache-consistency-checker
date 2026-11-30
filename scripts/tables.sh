#!/usr/bin/env bash
# Regenerate every evaluation table from the raw records.
set -eu
go run ./cmd/ccc tables -out docs/EVALUATION_TABLES.md eval/raw/*.jsonl
