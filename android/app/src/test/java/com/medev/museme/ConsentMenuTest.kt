package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/** v0.4.1: exactly two buttons, Approve/Deny dropdown menus. */
class ConsentMenuTest {
    private val now = 1_700_000_000_000L
    private val launch = RuleTarget.launch("com.example.app", "Example")

    @Test
    fun exactlyTwoButtons() {
        assertEquals(2, ConsentMenuLogic.BUTTON_LABELS.size)
        assertEquals(
            listOf("Approve ▾", "Deny ▾"),
            ConsentMenuLogic.BUTTON_LABELS,
        )
    }

    @Test
    fun approveMenuChoicesInOrder() {
        assertEquals(
            listOf(
                ConsentChoice.APPROVE_ONCE,
                ConsentChoice.APPROVE_SESSION,
                ConsentChoice.APPROVE_ALWAYS,
                ConsentChoice.APPROVE_1H,
                ConsentChoice.APPROVE_NEXT5,
            ),
            ConsentMenuLogic.approveChoices(rememberable = true),
        )
        // Labels the user actually reads in the dropdown.
        assertEquals(
            listOf(
                "Approve once",
                "Approve for this session",
                "Always allow this exact thing",
                "Approve for 1 hour",
                "Approve next 5 times",
            ),
            ConsentMenuLogic.approveChoices(true)
                .map { ConsentMenuLogic.label(it) },
        )
        assertTrue(
            ConsentMenuLogic.approveChoices(true).all { it.approved },
        )
    }

    @Test
    fun denyMenuChoicesInOrder() {
        assertEquals(
            listOf(
                ConsentChoice.DENY_ONCE,
                ConsentChoice.DENY_ALWAYS,
                ConsentChoice.DENY_PAUSE,
                ConsentChoice.SNOOZE,
            ),
            ConsentMenuLogic.denyChoices(rememberable = true),
        )
        assertEquals(
            listOf(
                "Deny once",
                "Deny always this exact thing",
                "Deny + pause Muse",
                "Ask me later",
            ),
            ConsentMenuLogic.denyChoices(true)
                .map { ConsentMenuLogic.label(it) },
        )
        assertTrue(
            ConsentMenuLogic.denyChoices(true).none { it.approved },
        )
    }

    @Test
    fun neverRememberMenusHaveNoRememberedChoices() {
        assertEquals(
            listOf(ConsentChoice.APPROVE_ONCE),
            ConsentMenuLogic.approveChoices(rememberable = false),
        )
        assertEquals(
            listOf(
                ConsentChoice.DENY_ONCE,
                ConsentChoice.DENY_PAUSE,
                ConsentChoice.SNOOZE,
            ),
            ConsentMenuLogic.denyChoices(rememberable = false),
        )
        // No menu choice creates a rule for never-remember targets.
        val engine = RuleEngine()
        val pairing = RuleTarget.neverRemember(
            ApprovalCategories.PAIRING, "Pair a Muse",
        )
        for (choice in ConsentMenuLogic.approveChoices(false) +
            ConsentMenuLogic.denyChoices(false)) {
            assertNull(
                engine.createFromChoice(pairing, choice, "overlay", now),
            )
        }
    }

    @Test
    fun backIsDenyOnceAndGuardBlocksApprove() {
        assertEquals(ConsentChoice.DENY_ONCE, ConsentMenuLogic.backChoice)
        assertFalse(ConsentMenuLogic.backChoice.approved)
        assertFalse(ConsentMenuLogic.backChoice.createsRule)
        // 800 ms guard applies before any approve menu choice.
        assertFalse(ConsentGuard.approveAllowed(now, now + 799))
        assertTrue(ConsentGuard.approveAllowed(now, now + 800))
    }

    @Test
    fun approve1hExpiresAfterOneHour() {
        val engine = RuleEngine()
        val rule = engine.createFromChoice(
            launch, ConsentChoice.APPROVE_1H, "overlay", now,
        )!!
        assertEquals(RuleScope.SESSION, rule.scope)
        assertEquals(now + RuleEngine.LIMITED_EXPIRY_MS, rule.expiresAtMs)
        assertEquals(0, rule.maxUses)
        assertTrue(
            engine.check(launch, "network", now + 59 * 60_000)
                is RuleCheck.Allow,
        )
        assertTrue(
            engine.check(launch, "network", now + 61 * 60_000)
                is RuleCheck.Ask,
        )
    }

    @Test
    fun approveNext5ExhaustsAfterFiveUses() {
        val engine = RuleEngine()
        val rule = engine.createFromChoice(
            launch, ConsentChoice.APPROVE_NEXT5, "activity", now,
        )!!
        assertEquals(RuleScope.SESSION, rule.scope)
        assertEquals(0L, rule.expiresAtMs)
        assertEquals(5, rule.maxUses)
        repeat(5) { i ->
            assertTrue(
                "use $i",
                engine.check(launch, "network", now + i) is RuleCheck.Allow,
            )
        }
        // Sixth identical request asks again.
        assertTrue(
            engine.check(launch, "network", now + 10) is RuleCheck.Ask,
        )
    }

    @Test
    fun newChoicesWireAndResultTypes() {
        assertEquals(
            ConsentChoice.APPROVE_1H,
            ConsentChoice.fromWire("approve_1h"),
        )
        assertEquals(
            ConsentChoice.APPROVE_NEXT5,
            ConsentChoice.fromWire("approve_next5"),
        )
        // Legacy combined choice still parses (old wire compat).
        assertEquals(
            ConsentChoice.APPROVE_LIMITED,
            ConsentChoice.fromWire("approve_limited"),
        )
        assertEquals(
            ConsentResult.APPROVED_ONCE,
            ConsentResult.forChoice(ConsentChoice.APPROVE_1H),
        )
        assertEquals(
            ConsentResult.APPROVED_ONCE,
            ConsentResult.forChoice(ConsentChoice.APPROVE_NEXT5),
        )
        assertTrue(ConsentChoice.APPROVE_1H.createsRule)
        assertTrue(ConsentChoice.APPROVE_NEXT5.createsRule)
        // Voice/shade surfaces still cannot create these rules.
        val engine = RuleEngine()
        for (surface in listOf("voice", "notification", "network")) {
            assertNull(
                engine.createFromChoice(
                    launch, ConsentChoice.APPROVE_NEXT5, surface, now,
                ),
            )
        }
    }
}
