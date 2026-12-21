package com.medev.museme

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ConsentGuardTest {
    @Test
    fun approveBlockedDuringGuard() {
        assertFalse(ConsentGuard.approveAllowed(1_000L, 1_000L))
        assertFalse(ConsentGuard.approveAllowed(1_000L, 1_799L))
    }

    @Test
    fun approveAllowedAfterGuard() {
        assertTrue(ConsentGuard.approveAllowed(1_000L, 1_800L))
        assertTrue(ConsentGuard.approveAllowed(1_000L, 60_000L))
    }
}
