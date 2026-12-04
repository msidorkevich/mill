# Gradle test data

Recorded from real runs of `./gradlew --console=plain` (Gradle 9.9.3, Temurin 25.0.5.1, macOS)
on a two-module JUnit 5 project (`lib`, and `app` depending on `lib`), with the host name and
paths replaced (`build-host`, `/work/demo`). Each scenario has `output.txt` (stdout and
stderr), `exit-code` and, where Gradle wrote them, `reports/<module>/build/test-results/test/TEST-*.xml`.

| Scenario | Command | What it shows |
|---|---|---|
| `failing-tests` | `./gradlew check --continue` | `CalcTest.addsTwoNumbers` fails an assertion; `AppTest.failsWithError` throws `IllegalStateException`, which JUnit 5 reports as `<failure>`, not `<error>`. Test case names carry `()` (`addsTwoNumbers()`); a `--tests` filter takes the name without them. |
| `compile-error` | `./gradlew check` | `:app:compileJava` fails: no reports are written, and the failing task is named only in the `FAILURE: Build failed` block. |
| `skipped-tests` | `./gradlew check` | `diff.patch` adds one `@Disabled` test and one failed `Assumptions.assumeTrue`; both are `<skipped>` in the report. |
