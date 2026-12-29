"""Check actual go test -json events, including build-tagged and nested test cases."""

import itertools
import json
import sys


def check_events(events, suite):
    package = "star-fire/internal/models" if suite == "mysql" else "star-fire/client/internal/client"
    prefix = {"e2e": "TestFailoverE2E", "affinity": "TestUnifiedAffinity", "mysql": "Test"}[suite]
    started, passed, unsuccessful = set(), set(), set()
    package_started = package_passed = False
    for line in events:
        event = json.loads(line)
        action, name = event["Action"], event.get("Test")
        if action in ("output", "build-output"):
            print(event["Output"], end="")
        elif action in ("fail", "build-fail", "skip"):
            unsuccessful.add(name or event.get("Package") or "build")
        elif event.get("Package") == package:
            if action == "start":
                package_started = True
            elif action == "pass" and not name:
                package_passed = True
            elif name and name.startswith(prefix):
                if action == "run":
                    started.add(name)
                elif action == "pass":
                    passed.add(name)

    if not package_started or not package_passed or unsuccessful or started != passed:
        sys.exit(f"{suite}: incomplete run or unsuccessful tests {sorted(unsuccessful | (started ^ passed))}")

    top = {name for name in passed if "/" not in name}
    leaves = {n for n in passed if not any(other.startswith(n + "/") for other in passed)}
    if suite == "affinity":
        expected = {prefix + name for name in (
            "SessionScope", "DirectPreview", "DirectDiversion", "Rollback", "LatePrimary", "AcrossTurns",
        )}
        for group, cases in (
            ("MeasuredMisses", ("direct", "personal")),
            ("AnthropicUsage", ("unified=false", "unified=true")),
            ("ReplicaCache", ("round-robin", "sticky")),
            ("FallbackEligibility", ("cache-cap", "full", "cooling", "rotated", "failed")),
            ("Rebinding", ("short-rate", "temporary-rate", "long-rate", "server-retry-after", "weak-auth", "balance")),
            ("Handoff", ("recover", "promote")),
        ):
            expected.add(prefix + group)
            expected.update(f"{prefix}{group}/{case}" for case in cases)
    elif suite == "mysql":
        expected = {
            "Test" + name for name in (
                "ChatGatewayIdentityIndexes", "ChatPriceCapSchemaUpgrade", "ChatPriceCapModes", "ChatPriceCapConcurrentCompatibility",
                "FailoverSharedProbeLease", "FailoverProbeReleaseAndFailure", "FailoverDiscoveryKeepsInferenceIsolation",
                "SettleChatOnce", "SettleChatOnceFreeAndInvalid", "ChatSettlementBalanceRace", "ChatSettlementRollback",
                "ChatSettlementUnknownCommit", "ChatSettlementUnknownCommit/committed", "ChatSettlementUnknownCommit/rolled-back",
                "ChatSettlementUnknownCommit/identical-retry-won", "ChatSettlementUnknownCommit/different-winner",
                "ChatReservationRechecksAfterMemberRead", "ChatMembershipCapacity", "ChatScoringIncomeWindow",
                "ChatFingerprintWrites", "ChatIncomeAggregation",
                "ChatRoutingMetrics", "ChatRoutingMetrics/10", "ChatRoutingMetrics/100",
            )
        }
    else:
        expected = {prefix + name for name in (
            "PinnedNodeLocalFailure", "RollbackDrain", "UpdateModelPrice", "EngineAffinity",
        )}
        kinds = ("direct", "personal")
        paths = ("chat/completions", "messages", "responses")
        modes = ("off", "shadow", "enforce")
        protocols = ("openai", "responses", "anthropic")
        conversions = tuple(f"{a}-to-{b}" for a, b in itertools.permutations(protocols, 2))
        native = tuple(f"{p}-to-{p}" for p in protocols)
        pairs = tuple(f"{a}-to-{b}" for a, b in itertools.product(kinds, repeat=2))
        for group, *axes in (
            ("Migrate", pairs, paths, ("stream=false", "stream=true")),
            ("MultiFormat", kinds, modes, paths, ("stream=false", "stream=true")),
            ("ModelFormats", kinds, modes),
            ("FormatRouting", paths),
            ("FormatCapacity", kinds),
            ("FormatEligibility", kinds, modes, paths),
            ("FormatMigration", kinds, modes, paths, ("stream=false", "stream=true")),
            ("PersonalLargeResponse", ("stream=false", "stream=true")),
            ("FormatSafety", kinds, modes, (*paths, "thinking-tool_choice", "thinking-temperature", "thinking-top_p")),
            ("FormatTools", kinds, conversions + native, ("stream=false", "stream=true")),
            ("FormatToolMedia", kinds, ("responses-to-openai", "anthropic-to-openai"), ("stream=false", "stream=true")),
            ("FormatConversion", kinds, conversions, ("stream=false", "stream=true")),
            ("FormatConversion", kinds, ("openai-to-responses", "openai-to-anthropic"), ("stream=true,usage=false",)),
            ("BillingFault", ("usage-insert", "lost-commit-ack")),
            ("NoCandidate", ("cache-cap", "same-billing", "same-quota", "unknown-account", "disabled", "absent", "unreadable-cap")),
            ("RateLimitRecovery", ("retry-after-cools-then-recovers", "affinity-waits-for-short-window", "total-dispatches-remain-bounded")),
            ("QuotaReset", (
                "persistent-pool-single-probe", "inconclusive-probe-keeps-pool-cooling", "confirmed-without-reset",
                "ambiguous-quota", "contradictory-explicit-type", "contradictory-explicit-code",
            )),
            ("Ingress", paths),
            ("ReplaySafety", ("responses", "item-reference", "messages", "lossless-replay")),
            ("UncommittedFailure", ("direct/responses", "personal/messages", "direct/chat/completions", "personal/chat/completions")),
            ("Cancel", ("personal-awaiting-first-frame", "personal-after-first-event", "short-wait", "before-migration")),
            ("PinnedEngine", ("independent", "shared-quota", "generation-changed", "control-disconnected")),
            ("NodeCompatibility", ("legacy-independent", "legacy-shared", "legacy-unverified-engines")),
            ("NodeCompatibility/legacy-reader", ("sdk", "raw", "anthropic", "responses")),
            ("MixedDirectCapacity", ("legacy-holds-last-slot", "enforce-holds-last-slot")),
            ("OffShadow", ("off", "shadow", "mixed-cohorts-discovery-and-control-success")),
            ("PriceAndMode", (
                "affinity-above-cheapest-layer", "affinity-in-repriced-layer", "stability-direct-first", "balanced-score-floor",
                "balanced-direct-off", "rerank", "above-cache-cap", "new-endpoint", "new-credential", "reserved-winner",
            )),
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
            expected.add(prefix + group.partition("/")[0])
            expected.update(f"{prefix}{group}/{'/'.join(case)}" for case in itertools.product(*axes))

    missing = expected - passed
    if missing:
        sys.exit(f"missing {suite} cases: {', '.join(sorted(missing))}")
    print(f"{suite}: {len(top)} top-level tests, {len(leaves)} leaf cases, 0 skipped")


if __name__ == "__main__":
    if sys.argv[1:] not in (["affinity"], ["e2e"], ["mysql"]):
        sys.exit("usage: check-chat-tests.py {affinity|e2e|mysql} < go-test.jsonl")
    check_events(sys.stdin, sys.argv[1])
