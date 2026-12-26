package ru.vpnc.quiclab

/** Health timers run only while the CPU can send probes. Rate limits use elapsed time. */
internal class VpnTiming(private val elapsed: () -> Long, private val uptime: () -> Long) {
    private var lastReply = 0L
    private var lastEcho = 0L
    var verifiedAt = 0L
        private set

    fun start() {
        lastReply = uptime()
        lastEcho = lastReply
        verifiedAt = 0L
    }

    fun pathStarted() {
        lastEcho = uptime()
        verifiedAt = 0L
    }

    fun reply() {
        lastReply = uptime()
        lastEcho = lastReply
        verifiedAt = elapsed()
    }

    fun silence() = uptime() - lastEcho
    fun needsReconnect(connected: Boolean, interval: Long) =
        !connected || uptime() - lastReply > maxOf(15_000L, interval * 4)

    fun interval(mode: Long, interactive: Boolean, vless: Boolean, bond: Boolean) = when {
        // Bond paths have an independent 10s idle timeout.
        mode == 0L && !interactive && !bond -> 25_000L
        vless || mode == 0L -> 5000L
        else -> mode
    }

    fun checkExit(interactive: Boolean, dueAt: Long): Boolean {
        if (!interactive || verifiedAt == 0L) return false
        val now = elapsed()
        return now >= dueAt && now - verifiedAt < 2000L
    }
}
