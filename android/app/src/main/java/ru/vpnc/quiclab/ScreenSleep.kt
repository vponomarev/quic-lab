package ru.vpnc.quiclab

/** Screen-off alone can mean audio playback. Keep sleep mode through brief
 * maintenance windows once we observe suspend, until the screen is interactive. */
internal class ScreenSleep(private val elapsed: () -> Long, private val uptime: () -> Long) {
    private var baseline: Long? = null
    private var suspended = false

    fun screen(interactive: Boolean, idle: Boolean = false) {
        if (interactive) {
            baseline = null
            suspended = false
        } else {
            if (baseline == null) baseline = elapsed() - uptime()
            if (idle) suspended = true
        }
    }

    fun slept(): Boolean {
        val start = baseline ?: return false
        if (!suspended && elapsed() - uptime() - start >= 1000L) suspended = true
        return suspended
    }
}
