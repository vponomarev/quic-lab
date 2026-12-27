package ru.vpnc.quiclab

import org.junit.Assert.*
import org.junit.Test

class MdmSleepPolicyTest {
    private var elapsed = 120_000L
    private var uptime = 10_000L
    private val policy = MdmSleepPolicy({ elapsed }, { uptime })
    private val twoHours = 7_200_000L

    @Test fun screenOffWithoutSuspendKeepsNormalSyncAndSampling() {
        policy.screen(false)
        elapsed += twoHours
        uptime += twoHours
        assertFalse(policy.sleeping())
        assertEquals(0L, policy.pollDelay())
    }

    @Test fun suspendDuringLongPollSuppressesReportsSamplingAndFurtherPolls() {
        policy.screen(false)
        elapsed += 45_000
        assertTrue(policy.sleeping())
        assertEquals(twoHours, policy.pollDelay())
        elapsed += 60_000
        uptime += 60_000
        policy.screen(false)
        assertTrue(policy.sleeping())
        assertEquals(twoHours - 60_000, policy.pollDelay())
    }

    @Test fun overduePollRunsOnceAndFailureCannotTriggerImmediateRetries() {
        policy.screen(false)
        elapsed += 1_000
        assertEquals(twoHours, policy.pollDelay())
        elapsed += 3 * twoHours
        assertEquals(0L, policy.pollDelay())
        assertTrue(policy.sleeping())
        assertEquals(twoHours, policy.pollDelay())
    }

    @Test fun wakeCancelsWaitAndNextSleepStartsFresh() {
        policy.screen(false)
        elapsed += 20_000
        assertEquals(twoHours, policy.pollDelay())
        elapsed += twoHours - 1
        policy.screen(true)
        assertFalse(policy.sleeping())
        assertEquals(0L, policy.pollDelay())
        policy.screen(false)
        assertFalse(policy.sleeping())
        elapsed += 1000
        assertEquals(twoHours, policy.pollDelay())
    }

    @Test fun serviceRestartInDeviceIdleDoesNotStartNormalTraffic() {
        policy.screen(false, idle = true)
        assertTrue(policy.sleeping())
        assertEquals(twoHours, policy.pollDelay())
        policy.screen(true)
        assertFalse(policy.sleeping())
    }
}
