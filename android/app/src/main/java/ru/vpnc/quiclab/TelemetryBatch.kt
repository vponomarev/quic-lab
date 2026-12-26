package ru.vpnc.quiclab

/** Shared by the continuous control loop and the radio sampler. Quiet jobs
 * already run infrequently and may flush their queue within the job window. */
internal class TelemetryBatch {
    private var nextAttempt = 0L

    @Synchronized fun due(now: Long, quiet: Boolean): Boolean {
        if (!quiet && now < nextAttempt) return false
        nextAttempt = now + 5 * 60_000L
        return true
    }
}
