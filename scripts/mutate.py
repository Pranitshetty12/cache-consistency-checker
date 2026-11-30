"""Mutation check: break one critical rule at a time and require the test written for it to fail.

A catch counts only if the code still compiles and the named test itself reports failure.
Run in a clean checkout: python scripts/mutate.py
"""
import pathlib
import subprocess
import sys

# name, file, original text, mutated text, package, test
MUTATIONS = [
    ("converges ignores a stale cache", "internal/rules/rules.go",
     "if f.Cached && !eq(f.Cache, f.DB) {", "if f.Cached && !eq(f.Cache, f.DB) && f.DB == nil {",
     "./internal/rules", "TestRules"),
    ("read your writes accepts any version", "internal/rules/rules.go",
     "vs[mine].Step < w.Start || got >= mine {", "vs[mine].Step < w.Start || got >= 0 {",
     "./internal/rules", "TestRules"),
    ("valid values accepts values from the future", "internal/rules/rules.go",
     "if vs[i].Step <= by && eq(vs[i].Value, value) {", "if eq(vs[i].Value, value) {",
     "./internal/rules", "TestRules"),
    ("pruning treats a write and a read as independent", "internal/engine/engine.go",
     "|| overlap(f.Writes, g.Reads) || overlap(f.Reads, g.Writes)", "",
     "./internal/engine", "TestDependentIsConservative"),
    ("replay does not compare replies", "internal/checker/checker.go",
     "if a[i].Reply != b[i].Reply {", "if false {",
     "./internal/checker", "TestFindShrinkReplayAndFixed"),
    ("unsupported Redis commands are forwarded", "internal/proxy/redis.go",
     'return c, unsup("Redis command %s", c.verb)', "c.pass = true\n\t\treturn c, nil",
     "./internal/proxy", "TestRedisUnsupportedIsNeverForwarded"),
]


def main() -> int:
    caught = 0
    for name, file, old, new, pkg, test in MUTATIONS:
        path = pathlib.Path(file)
        text = path.read_text(encoding="utf-8")
        if text.count(old) != 1:
            print(f"BROKEN   {name}: the text to change occurs {text.count(old)} times")
            continue
        try:
            path.write_text(text.replace(old, new), encoding="utf-8", newline="\n")
            run = subprocess.run(["go", "test", "-count=1", "-run", f"^{test}$", pkg], capture_output=True, text=True, timeout=300)
        finally:
            path.write_text(text, encoding="utf-8", newline="\n")
        if run.returncode != 0 and f"--- FAIL: {test}" in run.stdout:
            caught += 1
            print(f"caught   {name} ({test})")
        else:
            print(f"MISSED   {name} ({test})\n{run.stdout[-500:]}{run.stderr[-500:]}")
    print(f"{caught} of {len(MUTATIONS)} mutations caught")
    return 0 if caught == len(MUTATIONS) else 1


sys.exit(main())
