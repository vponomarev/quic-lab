package ru.vpnc.quiclab

import org.junit.Assert.*
import org.junit.Test

class VpnTimingTest {
    private var elapsed = 100_000L
    private var awake = 5_000L
    private val timer = VpnTiming({ elapsed }, { awake })

    @Test fun suspendDoesNotBreakLiveTunnelButDeadTransportRecoversImmediately() {
        timer.reply()
        elapsed += 180_000
        awake += 100
        assertFalse(timer.needsReconnect(true, 5000))
        assertFalse(MigrationPolicy().isStalled(timer.silence(), 100.0, 5000))
        assertTrue(timer.needsReconnect(false, 5000))
        awake += 20_000
        elapsed += 20_000
        assertTrue(timer.needsReconnect(true, 5000))
        timer.reply()
        assertFalse(timer.needsReconnect(true, 5000))
    }

    @Test fun backgroundHealthIsSparseAndExplicitMeasurementsArePreserved() {
        assertEquals(25000L, timer.interval(0, false, false, false))
        assertEquals(5000L, timer.interval(0, true, false, false))
        assertEquals(1000L, timer.interval(1000, true, false, false))
        assertEquals(5000L, timer.interval(5000, false, false, false))
        assertEquals(5000L, timer.interval(0, false, false, true))
    }

    @Test fun suspendDelaysOnlyControlProbesAndNeverTransportRecovery() {
        timer.screen(false)
        timer.start()
        elapsed += 90_000
        awake += 90_000
        assertEquals(25_000L, timer.interval(0, false, false, false))
        elapsed += 110_000
        awake += 21_000
        val sleeping = timer.interval(0, false, false, false)
        assertEquals(900_000L, sleeping)
        assertFalse(timer.needsReconnect(true, sleeping))
        assertTrue(timer.needsReconnect(false, sleeping))
        assertFalse(MigrationPolicy().isStalled(timer.silence(), 100.0, sleeping))
        assertEquals(25_000L, timer.interval(0, false, true, false))
        assertEquals(5000L, timer.interval(0, false, false, true))
        assertEquals(1000L, timer.interval(1000, false, false, false))
        timer.screen(true)
        assertEquals(1000L, timer.interval(1000, true, false, false))
        timer.screen(false)
        assertEquals(25_000L, timer.interval(0, false, false, false))
    }

    @Test fun automaticExitCheckWaitsForScreenAndRecentReply() {
        timer.reply()
        assertFalse(timer.checkExit(false, 0))
        assertFalse(timer.checkExit(true, elapsed + 1))
        assertTrue(timer.checkExit(true, elapsed))
        elapsed += 3000
        awake += 3000
        assertFalse(timer.checkExit(true, 0))
    }

    @Test fun controlAndSamplerShareBatchWindowAndQuietPassCanFlush() {
        val batch = TelemetryBatch()
        assertTrue(batch.due(0, false))
        assertFalse(batch.due(30_000, false))
        assertFalse(batch.due(299_999, false))
        assertTrue(batch.due(300_000, false))
        assertTrue(batch.due(330_000, true))
        assertFalse(batch.due(340_000, false))
    }
}
