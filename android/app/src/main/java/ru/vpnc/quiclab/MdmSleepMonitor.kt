package ru.vpnc.quiclab

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.os.PowerManager
import android.os.SystemClock
import androidx.core.content.ContextCompat
import java.io.Closeable

/** Service-local waits never wake the device. SCREEN_ON releases even a long wait. */
internal class MdmSleepMonitor(
    private val context: Context,
    private val onWake: () -> Unit = {}
) : Closeable {
    private val power = context.getSystemService(PowerManager::class.java)
    private val policy = MdmSleepPolicy(SystemClock::elapsedRealtime, SystemClock::uptimeMillis)
    private val lock = Object()
    private val receiver = object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) {
            val interactive = power.isInteractive
            synchronized(lock) {
                policy.screen(interactive, power.isDeviceIdleMode)
                if (interactive) lock.notifyAll()
            }
            if (interactive) onWake()
        }
    }

    init {
        val filter = IntentFilter(Intent.ACTION_SCREEN_ON).apply { addAction(Intent.ACTION_SCREEN_OFF) }
        ContextCompat.registerReceiver(context, receiver, filter, ContextCompat.RECEIVER_NOT_EXPORTED)
        policy.screen(power.isInteractive, power.isDeviceIdleMode)
    }

    fun sleeping() = synchronized(lock) { policy.sleeping() }

    fun awaitPoll() = synchronized(lock) {
        while (true) {
            val delay = policy.pollDelay()
            if (delay == 0L) break
            lock.wait(delay)
        }
    }

    fun awaitSample() = synchronized(lock) {
        while (policy.sleeping()) lock.wait()
    }

    fun pause(ms: Long) = synchronized(lock) { lock.wait(ms) }

    override fun close() = context.unregisterReceiver(receiver)
}
