package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class ApprovalRulesTest {
    private val now = 1_700_000_000_000L
    private val launch = RuleTarget.launch("com.example.app", "Example")
    private val otherLaunch = RuleTarget.launch("com.example.other", "Other")

    private fun engine(events: MutableList<String> = mutableListOf()): RuleEngine =
        RuleEngine { event, detail, result -> events.add("$event $detail $result") }

    @Test
    fun exactMatchOnly() {
        val e = engine()
        assertTrue(e.check(launch, "network", now) is RuleCheck.Ask)
        val rule = e.createFromChoice(
            launch, ConsentChoice.APPROVE_ALWAYS, "overlay", now,
        )
        assertNotNull(rule)
        assertTrue(e.check(launch, "network", now + 1) is RuleCheck.Allow)
        // A different package never matches: no wildcards/prefixes.
        assertTrue(e.check(otherLaunch, "network", now + 1) is RuleCheck.Ask)
        // Same package, different category: no match.
        val asClipboard = RuleTarget(
            ApprovalCategories.CLIPBOARD_WRITE, "com.example.app", "x",
        )
        assertTrue(e.check(asClipboard, "network", now + 1) is RuleCheck.Ask)
    }

    @Test
    fun clipboardRuleStoresHashNotText() {
        val target = RuleTarget.clipboardWrite("secret text")
        assertEquals(64, target.target.length)
        assertFalse(target.display.contains("secret"))
        val e = engine()
        e.createFromChoice(target, ConsentChoice.DENY_ALWAYS, "activity", now)
        assertTrue(e.check(target, "network", now) is RuleCheck.Deny)
        // Different exact text asks again.
        assertTrue(
            e.check(
                RuleTarget.clipboardWrite("secret text!"), "network", now,
            ) is RuleCheck.Ask,
        )
    }

    @Test
    fun denyAlwaysBlocksSilentlyUntilRevoked() {
        val e = engine()
        val rule = e.createFromChoice(
            launch, ConsentChoice.DENY_ALWAYS, "overlay", now,
        )!!
        val check = e.check(launch, "network", now + 1)
        assertTrue(check is RuleCheck.Deny)
        assertEquals(rule.id, (check as RuleCheck.Deny).rule.id)
        assertNotNull(e.revoke(rule.id))
        assertTrue(e.check(launch, "network", now + 2) is RuleCheck.Ask)
    }

    @Test
    fun alwaysExpiresAfter30Days() {
        val e = engine()
        val rule = e.createFromChoice(
            launch, ConsentChoice.APPROVE_ALWAYS, "overlay", now,
        )!!
        assertEquals(now + RuleEngine.DEFAULT_EXPIRY_MS, rule.expiresAtMs)
        assertTrue(
            e.check(launch, "network", rule.expiresAtMs - 1) is RuleCheck.Allow,
        )
        assertTrue(
            e.check(launch, "network", rule.expiresAtMs) is RuleCheck.Ask,
        )
        assertTrue(e.all().isEmpty())
    }

    @Test
    fun sessionRuleDiesWithSession() {
        val e = engine()
        e.createFromChoice(launch, ConsentChoice.APPROVE_SESSION, "activity", now)
        e.createFromChoice(
            otherLaunch, ConsentChoice.APPROVE_ALWAYS, "activity", now,
        )
        assertEquals(1, e.clearSessionRules("agent restarted"))
        assertTrue(e.check(launch, "network", now) is RuleCheck.Ask)
        assertTrue(e.check(otherLaunch, "network", now) is RuleCheck.Allow)
    }

    @Test
    fun limitedRuleHourAndMaxUses() {
        val e = engine()
        val rule = e.createFromChoice(
            launch, ConsentChoice.APPROVE_LIMITED, "overlay", now,
        )!!
        assertEquals(now + RuleEngine.LIMITED_EXPIRY_MS, rule.expiresAtMs)
        assertEquals(RuleEngine.LIMITED_MAX_USES, rule.maxUses)
        repeat(RuleEngine.LIMITED_MAX_USES) { i ->
            assertTrue(
                "use $i",
                e.check(launch, "network", now + i) is RuleCheck.Allow,
            )
        }
        // Exhausted: next identical request asks again.
        assertTrue(e.check(launch, "network", now + 99) is RuleCheck.Ask)
        assertTrue(e.all().isEmpty())
    }

    @Test
    fun neverRememberCategoriesRefused() {
        val e = engine()
        for (category in ApprovalCategories.NEVER_REMEMBER) {
            val target = RuleTarget.neverRemember(category, category)
            for (choice in listOf(
                ConsentChoice.APPROVE_SESSION,
                ConsentChoice.APPROVE_ALWAYS,
                ConsentChoice.APPROVE_LIMITED,
                ConsentChoice.DENY_ALWAYS,
            )) {
                assertNull(
                    "$category $choice",
                    e.createFromChoice(target, choice, "overlay", now),
                )
            }
            assertTrue(e.check(target, "network", now) is RuleCheck.Ask)
            assertNull(e.snooze(target, "overlay", now))
        }
        assertTrue(e.all().isEmpty())
    }

    @Test
    fun neverRememberForcesAskEvenForRememberableCategory() {
        // SCREENSHOT allows rules for brain requests, but a
        // neverRemember target must never create or use one.
        val e = engine()
        val target = RuleTarget.neverRemember(
            ApprovalCategories.SCREENSHOT, "Screenshot (per-shot)",
        )
        assertFalse(target.rememberable)
        assertNull(
            e.createFromChoice(
                target, ConsentChoice.APPROVE_ALWAYS, "overlay", now,
            ),
        )
        assertTrue(e.check(target, "network", now) is RuleCheck.Ask)
        assertTrue(e.all().isEmpty())
    }

    @Test
    fun nonCardSurfacesCannotCreateRulesAndOnlyNetworkUsesThem() {
        val e = engine()
        for (surface in listOf("notification", "network")) {
            assertNull(
                surface,
                e.createFromChoice(
                    launch, ConsentChoice.APPROVE_ALWAYS, surface, now,
                ),
            )
        }
        e.createFromChoice(launch, ConsentChoice.APPROVE_ALWAYS, "overlay", now)
        // Only the signed network surface may use a remembered
        // approval to skip consent; every other surface asks.
        assertTrue(e.check(launch, "notification", now) is RuleCheck.Ask)
        assertTrue(e.check(launch, "activity", now) is RuleCheck.Ask)
        assertTrue(e.check(launch, "network", now) is RuleCheck.Allow)
    }

    @Test
    fun onceChoicesCreateNothing() {
        val e = engine()
        for (choice in listOf(
            ConsentChoice.APPROVE_ONCE,
            ConsentChoice.DENY_ONCE,
            ConsentChoice.DENY_PAUSE,
        )) {
            assertNull(e.createFromChoice(launch, choice, "overlay", now))
        }
        assertTrue(e.all().isEmpty())
    }

    @Test
    fun snoozeSuppressesCardThenExpires() {
        val e = engine()
        e.createFromChoice(launch, ConsentChoice.APPROVE_ALWAYS, "overlay", now)
        // Snooze is checked before rules: ask-later wins for 5 min.
        val until = e.snooze(launch, "overlay", now)
        assertEquals(now + RuleEngine.SNOOZE_MS, until)
        val snoozed = e.check(launch, "network", now + 1)
        assertTrue(snoozed is RuleCheck.Snoozed)
        assertEquals(until, (snoozed as RuleCheck.Snoozed).untilMs)
        assertTrue(
            e.check(launch, "network", now + RuleEngine.SNOOZE_MS)
                is RuleCheck.Allow,
        )
    }

    @Test
    fun newestDecisionReplacesOlderForSameTarget() {
        val e = engine()
        e.createFromChoice(launch, ConsentChoice.APPROVE_ALWAYS, "overlay", now)
        e.createFromChoice(launch, ConsentChoice.DENY_ALWAYS, "overlay", now + 1)
        assertEquals(1, e.all().size)
        assertTrue(e.check(launch, "network", now + 2) is RuleCheck.Deny)
    }

    @Test
    fun revokeAllRestoresAskEveryTime() {
        val e = engine()
        e.createFromChoice(launch, ConsentChoice.APPROVE_ALWAYS, "overlay", now)
        e.createFromChoice(
            otherLaunch, ConsentChoice.DENY_ALWAYS, "activity", now,
        )
        e.snooze(launch, "overlay", now)
        assertEquals(2, e.revokeAll())
        assertTrue(e.check(launch, "network", now) is RuleCheck.Ask)
        assertTrue(e.check(otherLaunch, "network", now) is RuleCheck.Ask)
        assertEquals(0, e.snoozedCount(now))
    }

    @Test
    fun auditEventsForCreateUseExpireRevoke() {
        val events = mutableListOf<String>()
        val e = engine(events)
        val rule = e.createFromChoice(
            launch, ConsentChoice.APPROVE_ALWAYS, "overlay", now,
        )!!
        e.check(launch, "network", now + 1)
        e.check(launch, "network", now + RuleEngine.DEFAULT_EXPIRY_MS)
        val other = e.createFromChoice(
            otherLaunch, ConsentChoice.DENY_ALWAYS, "activity", now,
        )!!
        e.revoke(other.id)
        val kinds = events.map { it.substringBefore(' ') }
        assertEquals(
            listOf(
                "approval_rule_created",
                "approval_rule_used",
                "approval_rule_expired",
                "approval_rule_created",
                "approval_rule_revoked",
            ),
            kinds,
        )
        assertTrue(events.all { it.contains("target_sha256=") })
        assertEquals(1, rule.useCount)
        assertEquals(now + 1, rule.lastUsedAtMs)
    }

    @Test
    fun commandTargetIsExactHash() {
        val a = RuleTarget.command("fs_write", "write a.txt", "Write a.txt")
        val b = RuleTarget.command("fs_write", "write a.txt ", "Write a.txt")
        assertFalse(a.targetHash == b.targetHash)
    }

    @Test
    fun resultTypes() {
        assertEquals(
            ConsentResult.APPROVED_ONCE,
            ConsentResult.forChoice(ConsentChoice.APPROVE_ALWAYS),
        )
        assertEquals(
            ConsentResult.DENIED_ONCE,
            ConsentResult.forChoice(ConsentChoice.DENY_PAUSE),
        )
        assertEquals(
            ConsentResult.DENIED_ALWAYS,
            ConsentResult.forChoice(ConsentChoice.DENY_ALWAYS),
        )
        assertEquals(
            ConsentResult.SNOOZED,
            ConsentResult.forChoice(ConsentChoice.SNOOZE),
        )
    }

    @Test
    fun persistedJsonRoundTripAndNeverRememberDropped() {
        val e = engine()
        val rule = e.createFromChoice(
            launch, ConsentChoice.APPROVE_ALWAYS, "overlay", now,
        )!!
        e.check(launch, "network", now + 5)
        val loaded = ApprovalRule.fromJson(rule.toJson())
        assertNotNull(loaded)
        assertEquals(rule.id, loaded!!.id)
        assertEquals(1, loaded.useCount)
        assertEquals(now + 5, loaded.lastUsedAtMs)
        // A forged never-remember rule in the file is dropped.
        val forged = rule.toJson().put("category", "control_start")
        assertNull(ApprovalRule.fromJson(forged))
    }
}
