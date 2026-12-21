package com.medev.museme

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class PhysicalInputLogicTest {
    @Test fun clickDuringSessionIsPhysical() {
        assertTrue(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_VIEW_CLICKED, true, 10_000, 0))
    }
    @Test fun touchInteractionStartIsPhysical() {
        assertTrue(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_TOUCH_INTERACTION_START, true, 10_000, 0))
    }
    @Test fun scrollAndTextChangedArePhysical() {
        assertTrue(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_VIEW_SCROLLED, true, 10_000, 0))
        assertTrue(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_VIEW_TEXT_CHANGED, true, 10_000, 0))
    }
    @Test fun ownGestureEchoSuppressed() {
        assertFalse(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_VIEW_CLICKED, true, 10_000, 11_200))
    }
    @Test fun afterSuppressionWindowIsPhysical() {
        assertTrue(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_VIEW_CLICKED, true, 11_201, 11_200))
    }
    @Test fun inactiveSessionNeverPauses() {
        assertFalse(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_TOUCH_INTERACTION_START, false, 10_000, 0))
    }
    @Test fun endEventsIgnored() {
        assertFalse(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_TOUCH_INTERACTION_END, true, 10_000, 0))
        assertFalse(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_GESTURE_DETECTION_END, true, 10_000, 0))
    }
    @Test fun otherPackageEventsArePhysicalInBackground() {
        val other = PhysicalInputLogic.PackageCategory.OTHER
        // Click/scroll/selection/window-switch in another app or
        // the launcher, MuseME backgrounded: all pause.
        for (type in listOf(
            PhysicalInputLogic.TYPE_VIEW_CLICKED,
            PhysicalInputLogic.TYPE_VIEW_SCROLLED,
            PhysicalInputLogic.TYPE_VIEW_SELECTED,
            PhysicalInputLogic.TYPE_VIEW_TEXT_SELECTION_CHANGED,
            PhysicalInputLogic.TYPE_WINDOW_STATE_CHANGED,
            PhysicalInputLogic.TYPE_VIEW_CONTEXT_CLICKED,
        )) {
            assertTrue("type $type", PhysicalInputLogic.isPhysical(
                type, true, 10_000, 0, other))
        }
        // System UI (shade, recents) window change also pauses.
        assertTrue(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_WINDOW_STATE_CHANGED, true, 10_000, 0,
            PhysicalInputLogic.PackageCategory.SYSTEM))
    }
    @Test fun ownWindowChurnDoesNotFalsePause() {
        val own = PhysicalInputLogic.PackageCategory.OWN
        // Overlay hide/show for screenshots churns own windows.
        assertFalse(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_WINDOW_STATE_CHANGED, true, 10_000, 0, own))
        assertFalse(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_VIEW_SELECTED, true, 10_000, 0, own))
        // But a real own-package click (foreground touch) pauses.
        assertTrue(PhysicalInputLogic.isPhysical(
            PhysicalInputLogic.TYPE_VIEW_CLICKED, true, 10_000, 0, own))
    }
    @Test fun categoryClassification() {
        val own = "com.medev.museme"
        assertTrue(PhysicalInputLogic.categoryOf(own, own) ==
            PhysicalInputLogic.PackageCategory.OWN)
        assertTrue(PhysicalInputLogic.categoryOf("com.oppo.launcher", own) ==
            PhysicalInputLogic.PackageCategory.OTHER)
        assertTrue(PhysicalInputLogic.categoryOf("com.android.systemui", own) ==
            PhysicalInputLogic.PackageCategory.SYSTEM)
        assertTrue(PhysicalInputLogic.categoryOf(null, own) ==
            PhysicalInputLogic.PackageCategory.UNKNOWN)
        assertTrue(PhysicalInputLogic.categoryOf("", own) ==
            PhysicalInputLogic.PackageCategory.UNKNOWN)
    }
    @Test fun pauseSurvivesAppSwitching() {
        val st = ControlSessionState()
        st.start(0, 5)
        st.notePhysicalInput(1_000) // touch in foreground MuseME
        // App switches / window events never clear the pause;
        // only the 10 s clock does.
        assertTrue(st.isPhysicallyPaused(5_000))
        assertTrue(st.isPhysicallyPaused(10_999))
        assertFalse(st.isPhysicallyPaused(11_000))
        // Touch in a background app re-pauses from there.
        st.notePhysicalInput(20_000)
        assertTrue(st.isPhysicallyPaused(29_999))
        assertFalse(st.isPhysicallyPaused(30_000))
    }
    @Test fun pauseClockTenSecondsAndResumes() {
        val st = ControlSessionState()
        st.start(0, 5)
        st.notePhysicalInput(1_000)
        assertTrue(st.isPhysicallyPaused(1_000))
        assertTrue(st.isPhysicallyPaused(10_999))
        assertFalse(st.isPhysicallyPaused(11_000))
        // Re-touch extends.
        st.notePhysicalInput(10_500)
        assertTrue(st.isPhysicallyPaused(20_499))
        assertFalse(st.isPhysicallyPaused(20_500))
    }
}
