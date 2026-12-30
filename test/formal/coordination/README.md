# C2 coordination design check

Can an accepted upgrade leave a resize restart eligible and later transfer control to restore safely?
This Go model tests a proposed policy in isolation. It establishes no operator or cluster behavior.

Run the check from the repository root with the standard library only.

```sh
go test -count=1 -v ./test/formal/coordination
```

Each case prints a path to success, the reachable state and transition counts, and a witness for each
finding. Read `repeat` as an infinite repetition of the following actions. Missing or unexpected findings
fail the test.

## Bounds and assumptions

One installation has one stable upgrade request, one required storage restart, one independent backup,
one executor, one effect and one restore request. Acceptance makes the restart and backup eligible.
Each takes and releases exclusive ownership in a single action. The upgrade can reserve only after the
restart under the protected policy. Restore requests ownership at or after executor dispatch.

One optional pause prevents new grants and dispatches. A dispatched executor can still send.
`RetireExecutor` establishes that the executor can no longer send, but a request can still take
effect. Only `ConfirmEffect` supplies evidence of the outcome. Restore needs both retirement and
confirmation. Success also requires the restart, backup, completed restore and release of ownership.

All actions except `Pause` and `Wait` have weak fairness. An action that remains enabled must eventually
run. This assumes eventual resume, request delivery, executor retirement, effect application and fresh
confirmation. The unresolved case drops fairness for `ApplyEffect` and `ConfirmEffect` only. Both remain
possible. There are no crashes, replacement identities, retries of the effect, permanent failures with
a known outcome, or other changes of intent.

## What the checker verifies

The [model](model_test.go) has at most 4,608 states (five booleans, three owners, three permission
states, four sender states and four effect states) and 16 named actions. The [checker](check_test.go)
explores every reachable transition, including `Wait` at each state. There is no trace length limit.
It looks for a closed walk outside success where every required action runs or is disabled at least
once per repetition. The [tests](coordination_test.go) also check which states can reach success.

| Policy or assumption | Expected result |
| --- | --- |
| Protected | Every state can reach success. All safety checks pass and every fair execution completes. |
| No eventual resolution | Restore waits safely with the request in flight or the effect applied but unconfirmed. |
| Hold before resize | `AcceptUpgrade ReserveUpgrade` blocks the restart. Success is unreachable from that point. |
| Repeat acquisition | Every state can reach success. Repeating `ReserveUpgrade ReleaseForResize` disables the restart intermittently, so weak fairness permits starvation. |
| Unsafe handoff | Restore can take ownership while the executor can still send. A previously sent request can also produce `ApplyEffect` after `GrantRestore`. |
