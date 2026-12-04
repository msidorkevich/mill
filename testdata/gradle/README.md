# Gradle test data

`demo/` is a two-module Gradle project (`lib`, and `app` depending on `lib`) with JUnit 5
tests and the Gradle 9.9.3 wrapper. `recorded/` holds what real runs on it produced
(Gradle 9.9.3, Temurin 25.0.5.1, macOS), with the host name and paths replaced
(`build-host`, `/work/demo`). Each scenario directory has `output.txt` (stdout and stderr,
`--console=plain`), `exit-code` and `reports/<module>/build/test-results/test/TEST-*.xml`.

| Scenario | Command | Change to `demo/` |
|---|---|---|
| `pass` | `./gradlew check` | none |
| `failing-tests` | `./gradlew check --continue` | `CalcTest.addsTwoNumbers` expects 6; `AppTest.failsWithError` throws `IllegalStateException` (JUnit 5 reports it as `<failure>`, not `<error>`) |
| `compile-error` | `./gradlew check` | `App.java` uses an undefined variable: `:app:compileJava` fails and no reports are written |
| `skipped-tests` | `./gradlew check` | `diff.patch`: one `@Disabled` test and one failed `Assumptions.assumeTrue`, both `<skipped>` |
| `narrow-failing` | `./gradlew :lib:test --tests 'demo.lib.CalcTest'` | `CalcTest.addsTwoNumbers` expects 6 |

Test case names in the reports carry `()` (e.g. `addsTwoNumbers()`); a `--tests` filter takes
the method name without them.
