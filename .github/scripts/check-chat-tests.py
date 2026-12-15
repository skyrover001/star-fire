"""Check actual go test -json events, including build-tagged and nested test cases."""

import itertools
import json
import sys


def check_events(events, suite):
    passed = set()
    package_passed = False
    unsuccessful = set()
    for line in events:
        event = json.loads(line)
        action, name = event["Action"], event.get("Test")
        if action in ("output", "build-output"):
            print(event["Output"], end="")
        elif action in ("fail", "build-fail", "skip"):
            unsuccessful.add(name or event.get("Package") or "build")
        elif action == "pass":
            if name:
                passed.add(name)
            else:
                package_passed = True

    if unsuccessful or not package_passed:
        sys.exit(f"{suite}: incomplete run or unsuccessful tests {sorted(unsuccessful)}")

    top = {name for name in passed if "/" not in name}
    leaves = {n for n in passed if not any(other.startswith(n + "/") for other in passed)}
    print(f"{suite}: {len(top)} top-level tests, {len(leaves)} leaf cases, 0 skipped")
    if suite == "mysql":
        expected = {
            "Test" + name for name in (
                "ChatGatewayIdentityIndexes", "ChatPriceCapSchemaUpgrade", "ChatPriceCapModes", "ChatPriceCapConcurrentCompatibility",
                "FailoverSharedProbeLease", "FailoverProbeReleaseAndFailure", "FailoverDiscoveryKeepsInferenceIsolation",
                "SettleChatOnce", "SettleChatOnceFreeAndInvalid", "ChatSettlementBalanceRace", "ChatSettlementRollback",
                "ChatSettlementUnknownCommit", "ChatSettlementUnknownCommit/committed", "ChatSettlementUnknownCommit/rolled-back",
                "ChatSettlementUnknownCommit/identical-retry-won", "ChatSettlementUnknownCommit/different-winner",
                "ChatReservationRechecksAfterMemberRead", "ChatMembershipCapacity", "ChatScoringIncomeWindow",
                "ChatRoutingMetrics", "ChatRoutingMetrics/10", "ChatRoutingMetrics/100",
            )
        }
    else:
        prefix = "TestFailoverE2E"
        expected = {
            prefix + name for name in (
                "Migrate", "NoCandidate", "RateLimitRecovery", "QuotaReset", "Ingress", "CommittedStream",
                "UncommittedFailure", "NodeCompatibility", "PinnedEngine", "Cancel", "PriceAndMode", "ReplaySafety",
                "BillingFault", "OffShadow", "MixedDirectCapacity", "PinnedNodeLocalFailure", "RollbackDrain",
                "UpdateModelPrice", "CacheCapRollout", "ReservedPrice", "RoutingQueries", "MembershipDowngrade",
                "EngineAffinity", "ChatStreamEmptyAnswer", "ChatStreamWithoutChoices", "UsageBeforeChoice",
            )
        }
        kinds = ("direct", "personal")
        paths = ("chat/completions", "messages", "responses")
        modes = ("off", "shadow", "enforce")
        pairs = tuple(f"{a}-to-{b}" for a, b in itertools.product(kinds, repeat=2))
        for group, *axes in (
            ("Migrate", pairs, paths, ("stream=false", "stream=true")),
            ("CacheCapRollout", (*modes, "outside"), kinds),
            ("ReservedPrice", kinds, ("initial", "migration", "off", "shadow", "reselect", "read-error")),
            ("RoutingQueries", modes, ("10", "100")),
            ("MembershipDowngrade", modes),
            ("CommittedStream", kinds, paths),
            ("ChatStreamEmptyAnswer", ("direct/chat/completions", "personal/messages", "direct/responses")),
            ("ChatStreamWithoutChoices/enforce", kinds, paths, ("usage-only", "done-only", "no-backup", "done-no-backup")),
            ("ChatStreamWithoutChoices/off", kinds, paths, ("usage-only",)),
            ("ChatStreamWithoutChoices/shadow", kinds, paths, ("done-only", "no-backup")),
            ("UsageBeforeChoice", ("off", "enforce"), kinds, paths, ("early-only", "replaced", "cut")),
        ):
            expected.update(f"{prefix}{group}/{'/'.join(case)}" for case in itertools.product(*axes))
        routing = sum(n.startswith(prefix + "PriceAndMode/") for n in leaves)
        if routing < 10 or len(leaves) < 202:
            sys.exit(f"incomplete E2E coverage: {routing} price/routing cases, {len(leaves)} total leaf cases")

    missing = expected - passed
    if missing:
        sys.exit(f"missing {suite} cases: {', '.join(sorted(missing))}")


if __name__ == "__main__":
    if sys.argv[1:] not in (["e2e"], ["mysql"]):
        sys.exit("usage: check-chat-tests.py {e2e|mysql} < go-test.jsonl")
    check_events(sys.stdin, sys.argv[1])
