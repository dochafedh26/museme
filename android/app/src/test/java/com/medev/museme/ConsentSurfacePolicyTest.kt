package com.medev.museme

import org.junit.Assert.assertEquals
import org.junit.Test

class ConsentSurfacePolicyTest {
    @Test
    fun foregroundUiUsesActivityEvenWithOverlay() {
        assertEquals(
            ConsentSurfacePolicy.Primary.ACTIVITY,
            ConsentSurfacePolicy.primary(overlayGranted = true, uiForeground = true),
        )
        assertEquals(
            ConsentSurfacePolicy.Primary.ACTIVITY,
            ConsentSurfacePolicy.primary(overlayGranted = false, uiForeground = true),
        )
    }

    @Test
    fun backgroundWithOverlayUsesOverlayCard() {
        assertEquals(
            ConsentSurfacePolicy.Primary.OVERLAY,
            ConsentSurfacePolicy.primary(overlayGranted = true, uiForeground = false),
        )
    }

    @Test
    fun backgroundWithoutOverlayFallsBackToNotification() {
        assertEquals(
            ConsentSurfacePolicy.Primary.NOTIFICATION_ONLY,
            ConsentSurfacePolicy.primary(overlayGranted = false, uiForeground = false),
        )
    }
}
