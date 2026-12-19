# Test plan: st_1ma6n0ftm4q7c9ajm8hzrk

Measure the declared check's vet stage (`go vet ./...`) on the base tree: exit status and wall duration, before any new test exists. The stage lands only if it is green here and its duration keeps a full suite run inside the 600s bound.

```sh
cd "$(git rev-parse --show-toplevel)" || exit 1
ls go.work* 2>/dev/null && echo "(workspace file present)"
s=$(date +%s%N)
go vet ./... > "$OUT/vet-base.out" 2>&1
rc=$?
e=$(date +%s%N)
echo "go vet ./... exit=$rc duration_ms=$(( (e - s) / 1000000 ))"
echo "--- output ---"
cat "$OUT/vet-base.out"
exit $rc
```

The named composition test runs from inside the declared suite: on the broken fixture the stage's printf diagnostics must reach the test (exit non-zero, finding names the file and verb), and on the real tree the stage must be silent (exit 0, empty output). A nested go that cannot run vet fails the test loudly — no skip, no vacuous pass. gofmt on the new file must report nothing.

```sh produces=vetstage.log inputs=internal/toolchain/declaredcheck_test.go
cd "$(git rev-parse --show-toplevel)" || exit 1
gofmt -w internal/toolchain/declaredcheck_test.go
fmtbad=$(gofmt -l internal/toolchain/declaredcheck_test.go)
[ -z "$fmtbad" ] || { echo "gofmt: $fmtbad"; exit 1; }
go test ./internal/toolchain -run '^TestDeclaredCheckStageRunsFromTheDeclaredSuite$' -v > "$OUT/vetstage.log" 2>&1
rc=$?
cat "$OUT/vetstage.log"
echo "test exit=$rc"
exit $rc
```

The declared suite with the new stage inside it, against its bound: `go test ./...` must pass and finish inside the 600s suite bound. The stage's own cost was measured at ≤17s cold (block 1); the baseline suite without the stage ran at 1m8s. This block reports the combined number.

```sh produces=suite.log inputs=internal/toolchain/declaredcheck_test.go
cd "$(git rev-parse --show-toplevel)" || exit 1
s=$(date +%s%N)
go test ./... > "$OUT/suite.log" 2>&1
rc=$?
e=$(date +%s%N)
echo "go test ./... exit=$rc duration_ms=$(( (e - s) / 1000000 )) suite_bound_ms=600000"
if [ $rc -ne 0 ]; then grep -E '^(--- FAIL|FAIL|panic)' "$OUT/suite.log" | head -40; fi
exit $rc
```
