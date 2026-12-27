package ru.vpnc.quiclab

internal class MdmSleepPolicy(private val elapsed: () -> Long, uptime: () -> Long) {
    private val sleep = ScreenSleep(elapsed, uptime)
    private var nextPoll: Long? = null

    fun screen(interactive: Boolean, idle: Boolean = false) {
        sleep.screen(interactive, idle)
        if (interactive) nextPoll = null
    }

    fun sleeping() = sleep.slept()

    /** Reserve the next slot before doing I/O, including on failure. */
    fun pollDelay(): Long {
        if (!sleeping()) return 0L
        val now = elapsed()
        val due = nextPoll ?: (now + PERIOD_MS).also { nextPoll = it }
        if (now < due) return due - now
        nextPoll = now + PERIOD_MS
        return 0L
    }

    companion object {
        const val PERIOD_MS = 2 * 60 * 60 * 1000L
    }
}
