package ru.vpnc.quiclab

import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.os.ParcelFileDescriptor
import android.os.SystemClock
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import mobile.EventSink
import mobile.Gateway
import mobile.Mobile
import mobile.SocketBinder
import org.json.JSONObject

/** Serializes connection lifecycle and Android network events; recovers VPN transports without recreating the Android TUN. */
internal class VpnSession(
    private val cm: ConnectivityManager,
    private val service: android.net.VpnService?,
    private val config: JSONObject,
    private val tunFD: Int,
    private val budget: mobile.TrafficBudget? = null,
    private val selected: (Network, Int) -> Unit = { _, _ -> },
    private val availability: (Network, Int, Boolean) -> Unit = { _, _, _ -> },
    private val validation: (Network, Int, Boolean) -> Unit = { _, _, _ -> },
    private val output: (JSONObject) -> Unit,
    private val attached: ((Gateway) -> Unit)? = null,
    private val detached: ((Gateway) -> Unit)? = null,
    private val underlyingNetworks: (Array<Network>?) -> Unit = {},
) : AutoCloseable {
    private val isDemux = config.has("_exit_runtime")
    private val isBond = isDemux || config.optBoolean("max_availability")
    @Volatile private var demuxRuntime: mobile.ExitRuntime? = null
    private val runtimeNetworks = mutableMapOf<Int,Triple<Network?,Boolean,Boolean>>()
    private val relayAddresses = mutableMapOf<Int,JSONObject>()
    private val relayDNSRetry = mutableMapOf<Int,Long>()
    private val isRelay = config.optJSONObject("_exit_runtime")?.let { runtime ->
        runtime.has("target_endpoints") || runtime.optJSONObject("gateways")?.let { gateways ->
            gateways.keys().asSequence().any { id -> gateways.getJSONObject(id).let {
                it.optString("underlay_vless_config").isNotBlank() || it.optString("underlay_awg_config").isNotBlank()
            } }
        } == true
    } == true
    private val runtimeGenerations = mutableMapOf<Int,Long>()
    private val bondNetworks = mutableMapOf<Int, Network>()
    private val bondRetry = mutableMapOf<Int, Long>()
    private var bondResolverNetwork: Network? = null
    private fun refreshBondPaths() {
        if (!alive || !isBond) return
        if (demuxRuntime != null) { refreshDemuxNetworks(); refreshRelayStatus(); return }
        underlyingNetworks(networks.values.takeIf { it.isNotEmpty() }?.toTypedArray())
        for ((kind, network) in networks) {
            val name = if (kind == WIFI) "wifi" else "cell"
            if (kind == CELLULAR && (!cellAllowed() || client?.bondCellAllowed() == false)) {
                client?.dropBondPath(name); bondNetworks.remove(kind); continue
            }
            if ((bondRetry[kind] ?: 0L) > now()) continue
            bondRetry[kind] = now() + 5000
            try {
                if (bondNetworks[kind] != null && bondNetworks[kind] != network) client?.dropBondPath(name)
                client?.ensureBondPath(name, binder(network))
                if (bondNetworks[kind] != network) event("bond_path", "${label(kind)}: канал подключён")
                bondNetworks[kind] = network
            } catch (e: Exception) { event("bond_path_unavailable", "${label(kind)}: ${e.message}") }
        }
        val resolver=VpnDnsPolicy.selectBondResolver(networks,bondNetworks,cellAllowed() && client?.bondCellAllowed()!=false)
        if(resolver?.second!=bondResolverNetwork) {
            bondResolverNetwork=resolver?.second
            resolver?.let {selected(it.second,it.first)}
        }
    }
    private var activeConfig = JSONObject(config.toString())
    private val isAWG get() = activeConfig.optString("transport") == "awg"
    private val isVLESS get() = activeConfig.optString("transport") == "vless"
    private var sourceEndpoint = config.optString("endpoint")
    private val canonicalGroup=config.optJSONArray(AdaptiveGroups.CANDIDATES)
    private val groupURIs=canonicalGroup ?: config.optJSONArray("vless_uris")
    private val vlessGroup=if(!isBond && groupURIs!=null && (canonicalGroup!=null || isVLESS))VlessGroupPolicy(groupURIs.length(),
        (0 until groupURIs.length()).map{canonicalGroup?.getJSONObject(it)?.getString("connection_id") ?: "subscription"}) else null
    private val groupHealth = vlessGroup?.let { NormalGroupHealth((0 until requireNotNull(groupURIs).length()).map {
        canonicalGroup?.getJSONObject(it)?.getString("connection_id") ?: "subscription"
    }) }
    private val groupProber = vlessGroup?.let { NormalGroupProber { action -> submit(action) } }
    private var nextGroupCheckAt = 0L
    private var groupChecksEnabled = false
    private data class GroupStartRequest(val kind: Int, val network: Network, val index: Int, val reason: String)
    private var pendingGroupStart: GroupStartRequest? = null
    private data class GroupGateway(val gateway: Gateway, val configuration: JSONObject, val endpoint: String)
    private val mixedGroup = vlessGroup?.let { group -> MixedGroupSession<GroupGateway>(group,
        attach = { acquired -> synchronized(worker) {
            check(!closed) { "VPN-выход остановлен" }
            if (attached != null) attached.invoke(acquired.gateway) else acquired.gateway.attach(tunFD.toLong())
            client = acquired.gateway
            activeConfig = acquired.configuration
            sourceEndpoint = acquired.endpoint
        } },
        detach = { old ->
            finishExitEcho("Смена сервера группы")
            detached?.invoke(old.gateway)
            if (client === old.gateway) client = null
        },
        dispose = { it.gateway.stop() },
    ) }
    private fun groupEvent(reason:String){
        val group=vlessGroup?:return
        output(JSONObject().put("event","vless_group").put("index",group.current+1).put("count",groupURIs!!.length()).put("reason",reason)
            .put("transport",activeConfig.optString("transport")).put("time",System.currentTimeMillis()))
    }
    private fun groupCandidate(index:Int):String=canonicalGroup?.getJSONObject(index)?.getString("config") ?: Mobile.importVLESSConfig(groupURIs!!.getString(index))
    private fun rotateGroup(index:Int, reason:String="switched"){
        if(closed || !alive || !automatic)return
        val network=activeNetwork?:return
        if(activeKind==CELLULAR && !cellAllowed())return
        startGroup(activeKind,network,index,reason)
    }

    private fun resetGroupChecks() {
        groupProber?.cancel()
        groupHealth?.reset(requireNotNull(vlessGroup).current, now())
        nextGroupCheckAt = now() + 30000
        groupChecksEnabled = false
    }

    private fun groupProbeAllowed(kind: Int, network: Network): Boolean {
        if (closed || (kind == CELLULAR && !cellAllowed())) return false
        val caps = cm.getNetworkCapabilities(network) ?: return false
        if (!caps.hasTransport(kind)) return false
        return service?.let { VpnReserveSettings.allowed(it, kind,
            caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED)) } ?: true
    }

    private fun pathMeasurement(gateway: Gateway, owned: Boolean): GroupPathMeasurement {
        val probe = gateway.newPathProbe()
        return object : GroupPathMeasurement {
            override fun measure() = probe.measure().toDouble()
            override fun cancel() { probe.stop() }
            override fun close() { probe.stop(); if (owned) gateway.stop() }
        }
    }

    /** Diagnostics run on one separate worker and never attach a candidate to the router. */
    private fun checkGroupHealth(time: Long) {
        val health = groupHealth ?: return
        val prober = groupProber ?: return
        val network = activeNetwork ?: return
        val kind = activeKind
        if (!automatic || !alive || failedNetwork != null || !groupProbeAllowed(kind, network)) {
            if (groupChecksEnabled) resetGroupChecks()
            return
        }
        groupChecksEnabled = true
        val gateway = client?.takeIf { it.isConnected() } ?: return
        if (time < nextGroupCheckAt) return
        nextGroupCheckAt = time + 30000
        val index = health.nextCandidate(time) ?: return
        val candidate = canonicalGroup?.getJSONObject(index) ?: JSONObject()
            .put("connection_id", "subscription").put("config", groupCandidate(index))
        val projected = AdaptiveGroups.gateway(candidate, config)
        val token = epoch
        prober.start(
            allowed = { groupProbeAllowed(kind, network) },
            active = { pathMeasurement(gateway, false) },
            candidate = { valid ->
                val resolved = resolveEndpoint(projected.getString("endpoint"), network)
                check(valid()) { "Проверка отменена" }
                projected.put("endpoint", resolved.address).put("initial_path", physicalName(kind))
                if (projected.optString("hostname").isBlank()) projected.put("hostname", resolved.hostname)
                val temporary = Mobile.newGateway(object : EventSink { override fun onEvent(eventJSON: String) {} })
                try {
                    temporary.setRTT(false, 5000)
                    temporary.start(projected.toString(), binder(network, valid))
                    pathMeasurement(temporary, true)
                } catch (failure: Exception) { temporary.stop(); throw failure }
            },
        ) { activeMs, candidateMs ->
            if (!alive || !automatic || token != epoch || client !== gateway || activeNetwork != network || !groupProbeAllowed(kind, network)) return@start
            // Round start is conservative: slow acquisition must not refresh old evidence.
            health.active(time, activeMs)
            health.candidate(index, time, candidateMs)
            health.replacement(now())?.let { rotateGroup(it, "sustained_degradation") }
        }
    }
    private val worker = Executors.newSingleThreadScheduledExecutor()
    private val networks = mutableMapOf<Int, Network>()
    private val validated = mutableSetOf<Network>()
    private val callbacks = mutableListOf<ConnectivityManager.NetworkCallback>()
    private val unmetered = mutableSetOf<Network>()
    private var cellRequest: ConnectivityManager.NetworkCallback? = null
    private var manualCellUntil = 0L
    private var pendingCellStart: (() -> Unit)? = null
    private val reserveListener = android.content.SharedPreferences.OnSharedPreferenceChangeListener { _, _ -> submit { refreshReserve() } }
    private fun reserveAllowed(kind: Int, network: Network? = networks[kind]): Boolean =
        service?.let { VpnReserveSettings.allowed(it, kind, network in unmetered) } ?: true

    private fun cellAllowed() = budget?.cellAllowed() != false
    private var budgetReported = false
    private fun candidateAllowed(kind: Int, network: Network) =
        (kind != CELLULAR || cellAllowed()) &&
        policy.canProbeCandidate(kind == WIFI, alive && activeKind == CELLULAR, reserveAllowed(kind, network))

    private fun refreshReserve() {
        if (closed) return
        networks.forEach { (kind, network) ->
            if (!isBond && network != activeNetwork && !candidateAllowed(kind, network)) {
                client?.invalidatePath(key(network))
                readySince.remove(network)
                if (preparedNetwork == network) preparedNetwork = null
            }
        }
        if (demuxRuntime != null) refreshDemuxNetworks()
        val demuxDemand=demuxRuntime?.let {JSONObject(it.snapshot()).optBoolean("needs_cellular")}
        // A failed primary may acquire mobile data for recovery, even when prewarming is disabled.
        val needCell = cellAllowed() && (if (demuxDemand != null) alive && demuxDemand else if (isBond) alive && client?.bondCellAllowed() != false else (alive && (activeKind == CELLULAR || failedNetwork != null ||
            (automatic && reserveAllowed(CELLULAR)))) || now() < manualCellUntil)
        if (needCell && cellRequest == null) {
            val callback = object : ConnectivityManager.NetworkCallback() {}
            try {
                cm.requestNetwork(NetworkRequest.Builder().addTransportType(CELLULAR)
                    .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET).build(), callback)
                cellRequest = callback
            } catch (e: Exception) { event("network_request_failed", e.toString()) }
        } else if (!needCell) {
            cellRequest?.let { try { cm.unregisterNetworkCallback(it) } catch (_: IllegalArgumentException) {} }
            cellRequest = null
        }
    }
    @Volatile private var client: Gateway? = null
    private var researchSubscription:AutoCloseable?=null
    private val exitEchoLock = Any()
    private class ExitEchoLease(var output: ((JSONObject) -> Unit)?) {
        var gateway: Gateway? = null
        var generation = -1L
        var epoch = -1L
    }
    private var exitEchoLease: ExitEchoLease? = null

    /** A diagnostic lease uses only this session's existing Gateway. */
    internal fun startExitEcho(target: String, intervalMs: Long, output: (JSONObject) -> Unit): AutoCloseable {
        val lease = ExitEchoLease(output)
        synchronized(exitEchoLock) {
            check(!closed) { "VPN-выход остановлен" }
            exitEchoLease?.output = null
            exitEchoLease = lease
        }
        submit {
            if (synchronized(exitEchoLock) { exitEchoLease !== lease || lease.output == null }) return@submit
            try {
                val gateway = client?.takeIf { alive } ?: error("Выбранный VPN-выход недоступен")
                lease.gateway = gateway; lease.epoch = epoch
                gateway.startExitEcho(target,intervalMs)
                lease.generation = gateway.exitEchoGeneration()
            } catch (e: Exception) {
                finishExitEcho(e.message ?: "Диагностика недоступна",lease)
            }
        }
        return AutoCloseable {
            synchronized(exitEchoLock) {
                lease.output = null
                if (exitEchoLease === lease) exitEchoLease = null
            }
            submit {
                if (synchronized(exitEchoLock) { exitEchoLease == null } && client === lease.gateway) lease.gateway?.stopExitEcho()
            }
        }
    }
    private fun routeExitEcho(event: JSONObject) {
        val kind = event.optString("event")
        if (kind in listOf("disconnected","session_closed","session_lost")) {
            val expected = synchronized(exitEchoLock) { exitEchoLease }
            if (expected != null) submit { finishExitEcho("VPN-выход переподключён",expected) }
            return
        }
        if (kind != "exit_echo") return
        submit {
            val callback = synchronized(exitEchoLock) {
                exitEchoLease?.takeIf { it.gateway === client && it.epoch == epoch &&
                    it.generation == event.optLong("echo_generation",-2) }?.output
            }
            callback?.invoke(JSONObject(event.toString()))
        }
    }
    private fun finishExitEcho(reason: String, expected: ExitEchoLease? = null) {
        val ended = synchronized(exitEchoLock) {
            val lease = exitEchoLease ?: return
            if (expected != null && lease !== expected) return
            val callback = lease.output
            lease.output = null; exitEchoLease = null
            lease to callback
        }
        if (client === ended.first.gateway) ended.first.gateway?.stopExitEcho()
        ended.second?.invoke(JSONObject().put("event","exit_echo").put("terminal",true).put("error",reason))
    }
    private var alive = false
    private var reconnectRequired = false
    private val timing = VpnTiming(SystemClock::elapsedRealtime, SystemClock::uptimeMillis)
    private val allowSleepProbes = service != null && !isBond && mixedGroup == null &&
        config.optString("transport", "quic") in setOf("quic", "https")
    private var interactive = true
    @Volatile private var activeNetwork: Network? = null
    fun probeNetwork():Network?=activeNetwork
    private var activeKind = WIFI
    private var failedNetwork: Network? = null
    private var automatic = true
    private val policy = MigrationPolicy()
    private val readySince = mutableMapOf<Network, Long>()
    private val retryAt = mutableMapOf<Network, Long>()
    private val failures = mutableMapOf<Network, Int>()
    private var preparedNetwork: Network? = null
    private var preparedAt = 0L
    private var nextProbeAt = 0L
    private var nextExitCheckAt = 0L
    private var lastSwitchAt = 0L
    private var lastAttemptAt = 0L
    private var intervalMS = 50L
    private var rttMode = -1L
    private val rttReceiver = object : android.content.BroadcastReceiver() {
        override fun onReceive(context: android.content.Context?, intent: android.content.Intent?) { submit { refreshRTT(); refreshReserve() } }
    }
    private val rttListener = android.content.SharedPreferences.OnSharedPreferenceChangeListener { _, _ -> submit { refreshRTT() } }
    private fun refreshRTT() {
        val context = service ?: return // Echo retains its independent cadence.
        interactive = context.getSystemService(android.os.PowerManager::class.java).isInteractive
        if (allowSleepProbes) timing.screen(interactive)
        val mode = VpnRttSettings.interval(context, interactive)
        val interval = timing.interval(mode, interactive, isVLESS, isBond)
        if (mode == rttMode && interval == intervalMS) return
        rttMode = mode
        intervalMS = interval
        client?.setRTT(mode > 0, intervalMS)
        demuxRuntime?.setRTT(mode > 0, intervalMS)
        // Allow the first scheduled health reply before evaluating a stall.
        timing.start()
        output(JSONObject().put("event", "rtt_policy").put("enabled", mode > 0).put("interval_ms", intervalMS))
    }
    @Volatile private var awgPingSeen = false
    @Volatile private var smoothedRTT = 100.0
    @Volatile private var standbyRTT = 0.0

    private fun now() = SystemClock.elapsedRealtime()

    private fun key(network: Network) = network.networkHandle.toString()

    @Volatile private var epoch = 0L
    @Volatile private var closed = false

    init {
        require(service != null || (tunFD == -1 && attached != null)) { "Probe sessions must not attach a TUN" }
        service?.let {
            researchSubscription=ResearchSettings.observe { client?.researchChanged() }
            androidx.core.content.ContextCompat.registerReceiver(it, rttReceiver,
                android.content.IntentFilter().apply { addAction(android.content.Intent.ACTION_SCREEN_ON); addAction(android.content.Intent.ACTION_SCREEN_OFF) },
                androidx.core.content.ContextCompat.RECEIVER_NOT_EXPORTED)
            VpnRttSettings.preferences(it).registerOnSharedPreferenceChangeListener(rttListener)
            VpnReserveSettings.preferences(it).registerOnSharedPreferenceChangeListener(reserveListener)
        }
        watch(WIFI)
        watch(CELLULAR)
        worker.scheduleWithFixedDelay(
            {
                if (!closed)
                    try {
                        tick()
                    } catch (e: Exception) {
                        event("controller_error", e.toString())
                    }
            },
            100,
            100,
            TimeUnit.MILLISECONDS,
        )
    }

    private fun submit(action: () -> Unit) {
        synchronized(worker) { if (!closed) worker.execute { if (!closed) action() } }
    }

    private fun event(kind: String, detail: String) {
        if (!closed) output(JSONObject().put("event", kind).put("detail", detail))
    }

    fun setAutomatic(enabled: Boolean) = submit {
        automatic = enabled
        if (!enabled && pendingGroupStart != null) {
            pendingGroupStart = null
            if (client == null) alive = false
        }
        resetGroupChecks()
        refreshReserve()
        event(
            "auto_mode",
            if (enabled) "Автомиграция и восстановление VPN включены"
            else "Автомиграция выключена",
        )
        if (enabled && failedNetwork != null) recover("Автомиграция включена")
    }

    fun startOrMigrate(kind: Int, endpoint: String, name: String, pin: String, interval: Long): Unit =
        submit {
            try {
                if (kind == CELLULAR) { check(cellAllowed()) { "Общий лимит LTE исчерпан; доступен только Wi-Fi" }; manualCellUntil = now() + 15000; refreshReserve() }
                val network = networks[kind] ?: run {
                    if (kind == CELLULAR) {
                        pendingCellStart = { startOrMigrate(kind, endpoint, name, pin, interval) }
                        event("waiting_network", "Ожидаем мобильную сеть для ручного переключения")
                        return@submit
                    }
                    error("Сеть ${label(kind)} пока недоступна")
                }
                if (!alive && isDemux) { startDemux(kind,network,name); return@submit }
                if (alive && isBond) {
                    refreshBondPaths()
                    event("bond_policy", "Два пути управляются автоматически; приоритет у Wi-Fi")
                    return@submit
                }
                if (alive) {
                    migrate(kind, network, "Нажатие кнопки")
                } else {
                    // A button press explicitly starts a new experiment after a disconnect.
                    stopInternal()
                    if (mixedGroup != null) {
                        vlessGroup?.resetNetwork()
                        alive = true
                        activeKind = kind
                        activeNetwork = network
                        startGroup(kind,network,requireNotNull(vlessGroup).current,"started")
                        refreshReserve()
                        return@submit
                    }
                    val token = epoch
                    val current = Mobile.newGateway(gatewaySink(token))
                    client = current
                    rttMode = -1L
                    refreshRTT()
                    selected(network, kind)
                    sourceEndpoint = endpoint
                    val resolved = resolveEndpoint(sourceEndpoint, network)
                    config
                        .put("endpoint", resolved.address)
                        .put("hostname", name.ifBlank { resolved.hostname })
                    config.put("initial_path", if (kind == WIFI) "wifi" else "cell")
                    current.start(config.toString(), binder(network))
                    service?.let { current.setResearch(ResearchBridge.observer(it)) }
                    if (isBond) bondNetworks[kind] = network
                    if (attached != null) attached.invoke(current) else current.attach(tunFD.toLong())
                    nextExitCheckAt = 0L
                    alive = true
                    if(vlessGroup!=null)groupEvent("started")
                    reconnectRequired = false
                    timing.start()
                    if (service == null) intervalMS = if (isVLESS) 5000 else if (isAWG) 1000 else interval
                    lastSwitchAt = now()
                    smoothedRTT = 100.0
                    activeKind = kind
                    activeNetwork = network
                    refreshReserve()
                    event("active_network", label(kind))
                }
            } catch (e: Exception) {
                event("operation_failed", e.message ?: e.toString())
            }
        }

    private fun gatewaySink(token: Long, groupToken: Long? = null) = object : EventSink {
        override fun onEvent(eventJSON: String) {
            if (closed || token != epoch) return
            val e = JSONObject(eventJSON)
            submit {
                if (token != epoch || (groupToken != null && mixedGroup?.accepts(groupToken) != true)) return@submit
                routeExitEcho(e)
                val kind = e.optString("event")
                if (kind in listOf("echo", "health")) {
                    if (isAWG) awgPingSeen = true
                    timing.reply()
                    if (e.has("rtt_ms")) smoothedRTT = smoothedRTT * 0.875 + e.optDouble("rtt_ms",100.0) * 0.125
                    if (groupToken != null) { mixedGroup?.healthy(groupToken,now()); groupEvent("healthy") }
                }
                if (kind == "standby_ready") standbyRTT = e.optDouble("probe_ms")
                output(e)
                if (groupToken != null) {
                    if (automatic && kind in listOf("probe_unavailable", "disconnected", "path_unavailable")) {
                        groupEvent("probe_failed")
                        mixedGroup?.failed(groupToken,now())?.let { rotateGroup(it) }
                    }
                    return@submit
                }
                if (kind == "disconnected" && !isAWG && client?.isConnected() != true) {
                    reconnectRequired = true; failedNetwork = activeNetwork; retryAt.clear()
                    event("reconnecting","Транспорт закрыт. Восстанавливаем VPN; старые TCP-потоки завершены.")
                    recover("Соединение закрыто")
                }
                if (kind == "path_unavailable" && alive && e.optString("local") == client?.localAddress()) {
                    if (failedNetwork == null) retryAt.clear()
                    failedNetwork = activeNetwork
                    recover("Ошибка сокета текущей сети")
                }
            }
        }
    }

    /** Each candidate owns its native transport; only the surrounding router owns the TUN. */
    private fun startGroup(kind: Int, network: Network, preferred: Int, reason: String): Boolean {
        resetGroupChecks()
        val group = mixedGroup ?: return false
        // A canceled AWG check still owns its peer until dispose finishes. Keep the
        // current route while draining; do not misclassify lease contention as failure.
        if (groupProber?.isBusy() == true) {
            pendingGroupStart = GroupStartRequest(kind, network, preferred, reason)
            return true
        }
        pendingGroupStart = null
        var index: Int? = preferred
        var attempts = 0
        while (index != null && attempts++ < requireNotNull(groupURIs).length() && !closed) {
            if (kind == CELLULAR && !cellAllowed()) return false
            val candidateIndex = index
            val token = ++epoch
            val switched = group.replace(candidateIndex,now()) { groupToken ->
                val candidate = canonicalGroup?.getJSONObject(candidateIndex) ?: JSONObject()
                    .put("connection_id","subscription").put("config",groupCandidate(candidateIndex))
                val projected = AdaptiveGroups.gateway(candidate,config)
                val source = projected.getString("endpoint")
                val resolved = resolveEndpoint(source,network)
                check(!closed) { "VPN-выход остановлен" }
                projected.put("endpoint",resolved.address).put("initial_path",physicalName(kind))
                if (projected.optString("hostname").isBlank()) projected.put("hostname",resolved.hostname)
                val gateway = Mobile.newGateway(gatewaySink(token,groupToken))
                try {
                    gateway.start(projected.toString(),binder(network))
                    check(!closed) { "VPN-выход остановлен" }
                    service?.let { gateway.setResearch(ResearchBridge.observer(it)) }
                    GroupGateway(gateway,projected,source)
                } catch (failure: Exception) { gateway.stop(); throw failure }
            }
            if (switched) {
                resetGroupChecks()
                activeKind = kind; activeNetwork = network; failedNetwork = null
                selected(network,kind)
                reconnectRequired = false; awgPingSeen = false
                preparedNetwork = null; preparedAt = 0; readySince.clear()
                timing.start(); lastSwitchAt = now()
                smoothedRTT = 100.0; standbyRTT = 0.0; nextProbeAt = now()+500
                rttMode = -1; refreshRTT()
                if (service == null) intervalMS = if (isVLESS) 5000 else if (isAWG) 1000 else 50
                groupEvent(reason)
                event("active_network",label(kind))
                return true
            }
            groupEvent("candidate_failed")
            index = vlessGroup?.retry(now())
        }
        return false
    }

    private fun physicalName(kind:Int)=if(kind==WIFI) "wifi" else "cell"

    private fun refreshRelayStatus(){
        if(isRelay)demuxRuntime?.let {VlessRelayStatus.update(config.getJSONObject("_exit_runtime"),JSONObject(it.snapshot()))}
    }
    private fun refreshDemuxNetworks() {
        val runtime=demuxRuntime ?: return
        for(kind in listOf(WIFI,CELLULAR)) {
            val network=networks[kind]
            val allowed=kind!=CELLULAR || cellAllowed()
            val checkAllowed=reserveAllowed(kind,network)
            val state=Triple(network,allowed,checkAllowed)
            val changed=runtimeNetworks[kind]!=state
            val runtimeConfig=config.getJSONObject("_exit_runtime")
            val previous=if(changed) JSONObject() else relayAddresses[kind] ?: JSONObject()
            val readyPaths=if(isRelay)JSONObject(runtime.snapshot()).getJSONArray("paths") else org.json.JSONArray()
            val hasReadyOther=(0 until readyPaths.length()).any {val p=readyPaths.getJSONObject(it);p.optBoolean("ready") && p.optString("network")!=physicalName(kind)}
            val mayResolve=checkAllowed || network==activeNetwork || !hasReadyOther
            val needsDNS=isRelay && network!=null && allowed && mayResolve && previous.length()<runtimeConfig.getJSONObject("gateways").length()
            if(!changed && (!needsDNS || now()<(relayDNSRetry[kind]?:0L)))continue
            val resolved=if(needsDNS) {
                relayDNSRetry[kind]=now()+30000
                VlessRelayRuntime.resolve(runtimeConfig,previous){resolveEndpoint(it,requireNotNull(network)).address}
            } else previous
            if(!changed && resolved.length()==previous.length())continue
            val generation=if(changed) (runtimeGenerations[kind]?:0L)+1 else requireNotNull(runtimeGenerations[kind])
            val update=JSONObject().put("network",physicalName(kind)).put("available",network!=null)
                .put("allowed",allowed).put("reserve_check_allowed",checkAllowed).put("generation",generation)
            if(isRelay)update.put("underlay_endpoints",resolved)
            runtime.updateNetwork(update.toString(),network?.let {binder(it)})
            runtimeGenerations[kind]=generation;runtimeNetworks[kind]=state;relayAddresses[kind]=resolved
        }
        underlyingNetworks(networks.values.takeIf { it.isNotEmpty() }?.toTypedArray())
    }

    private fun startDemux(kind:Int,network:Network,name:String) {
        stopInternal()
        val shared=requireNotNull(budget) {"Demux requires the whole-run LTE budget"}
        val token=epoch
        val runtimeConfig=JSONObject(config.getJSONObject("_exit_runtime").toString())
        val profiles=runtimeConfig.getJSONObject("model").getJSONArray("profiles")
        val gateways=runtimeConfig.getJSONObject("gateways")
        for(i in 0 until profiles.length()) {
            val profile=profiles.getJSONObject(i)
            if(profile.getString("mode")=="disabled")continue
            val gateway=gateways.getJSONObject(profile.getString("id"))
            if(isRelay)continue // Inner hostname is resolved remotely through each VLESS path.
            val resolved=resolveEndpoint(profile.getString("endpoint"),network)
            profile.put("endpoint",resolved.address);gateway.put("endpoint",resolved.address)
            if(gateway.optString("hostname").isBlank()) gateway.put("hostname",name.ifBlank{resolved.hostname})
        }
        val initial=JSONObject().put("network",physicalName(kind))
            .put("available",true).put("allowed",true).put("reserve_check_allowed",reserveAllowed(kind,network)).put("generation",1)
        val resolved=if(isRelay) VlessRelayRuntime.resolve(runtimeConfig){resolveEndpoint(it,network).address} else JSONObject()
        if(isRelay)initial.put("underlay_endpoints",resolved)
        runtimeConfig.put("initial_network",initial)
        val runtime=Mobile.newExitRuntime(object:EventSink {
            override fun onEvent(eventJSON:String) {
                if(closed || token!=epoch)return
                val e=JSONObject(eventJSON)
                routeExitEcho(e)
                if(e.optString("event") in listOf("echo","health")) submit { if(token==epoch) timing.reply() }
                output(e)
                if(e.optString("event") in listOf("connected","session_rotated")) submit {
                    if(token!=epoch)return@submit
                    timing.start()
                    if(e.optString("event")!="connected")return@submit
                    val active=if(e.optString("network")=="cell") CELLULAR else WIFI
                    networks[active]?.let {n->activeKind=active;activeNetwork=n;selected(n,active);event("active_network",label(active))}
                }
                if(e.optString("event")=="session_lost") {
                    event("reconnecting","Общая сессия завершена; прежние потоки закрыты")
                    if(isRelay)submit {if(token==epoch)demuxRuntime?.let {VlessRelayStatus.update(config.getJSONObject("_exit_runtime"),JSONObject(it.snapshot()),true)}}
                }
            }
        })
        try {
            runtime.setTrafficBudget(shared)
            runtime.start(runtimeConfig.toString(),binder(network))
            demuxRuntime=runtime
            runtimeNetworks[kind]=Triple(network,true,reserveAllowed(kind,network));runtimeGenerations[kind]=1
            relayAddresses[kind]=resolved;relayDNSRetry[kind]=now()+30000
            val gateway=requireNotNull(runtime.gateway())
            client=gateway
            service?.let { gateway.setResearch(ResearchBridge.observer(it)) }
            if(attached!=null) attached.invoke(gateway) else gateway.attach(tunFD.toLong())
            alive=true;activeKind=kind;activeNetwork=network;selected(network,kind)
            nextExitCheckAt=0;reconnectRequired=false
            rttMode=-1;refreshRTT();refreshDemuxNetworks();refreshReserve()
            event("active_network",label(kind))
        }catch(e:Exception){demuxRuntime=null;runtime.stop();client=null;throw e}
    }
    private fun migrate(kind: Int, network: Network, reason: String) {
        if (network == activeNetwork && failedNetwork == null && !reconnectRequired) {
            event("active_network", label(kind))
            return
        }
        if(network!=activeNetwork)vlessGroup?.resetNetwork()
        event("migration_started", "$reason → ${label(kind)}")
        if (mixedGroup != null) {
            check(startGroup(kind,network,requireNotNull(vlessGroup).current,"switched")) { "Нет рабочего подключения группы" }
            manualCellUntil = 0; refreshReserve()
            return
        }
        val current = client ?: return
        if (reconnectRequired || isVLESS) {
            if (isVLESS) current.setEndpoint(resolveEndpoint(sourceEndpoint, network).address)
            event("reconnecting", "Новое соединение → ${label(kind)}")
            finishExitEcho("VPN-выход переподключён")
            current.reconnect(binder(network))
            reconnectRequired = false
            timing.start()
        } else {
            if (activeConfig.optString("transport") == "https") finishExitEcho("VPN-выход переподключён")
            current.migrateTo(key(network), binder(network))
        }
        preparedNetwork = null
        preparedAt = 0
        lastSwitchAt = now()
        timing.pathStarted()
        nextProbeAt = now() + 500
        activeKind = kind
        activeNetwork = network
        failedNetwork = null
        selected(network, kind)
        manualCellUntil = 0L
        refreshReserve()
        event("active_network", label(kind))
    }

    private fun recover(reason: String) {
        if (isBond) return
        if (!automatic || !alive || now() - lastAttemptAt < 750) return
        lastAttemptAt = now()
        failedNetwork = activeNetwork
        refreshReserve()
        val previous = activeNetwork
        val candidate =
            listOf(WIFI, CELLULAR)
                .mapNotNull { kind ->
                    networks[kind]
                        ?.takeIf { it != activeNetwork && (kind != CELLULAR || cellAllowed()) && (retryAt[it] ?: 0L) <= now() }
                        ?.let { kind to it }
                }
                .firstOrNull()
                ?: if ((mixedGroup != null || reconnectRequired || activeConfig.optString("transport") == "https" || isAWG || isVLESS) && failedNetwork != null)
                    networks[activeKind]
                        ?.takeIf { (activeKind != CELLULAR || cellAllowed()) && (retryAt[it] ?: 0L) <= now() }
                        ?.let { activeKind to it }
                else null
        if (candidate == null) {
            if (failedNetwork != previous)
                event("waiting_network", "$reason. Ожидаем доступную сеть для восстановления VPN.")
            failedNetwork = previous
            return
        }
        try {
            migrate(candidate.first, candidate.second, reason)
            previous?.let { penalize(it) }
        } catch (e: Exception) {
            failedNetwork = previous
            penalize(candidate.second)
            event("auto_migration_failed", e.message ?: e.toString())
        }
    }

    private fun penalize(network: Network) {
        val count = (failures[network] ?: 0) + 1
        failures[network] = count.coerceAtMost(5)
        retryAt[network] = now() + policy.retryDelay(count)
        readySince.remove(network)
        if (preparedNetwork == network) preparedNetwork = null
    }

    fun checkExitIP() = submit {
        if (alive && client?.isConnected() == true && config.optBoolean("probe_exit_ip")) {
            client?.checkExitIP()
            nextExitCheckAt = now() + 300_000L
        }
    }

    private fun tick() {
        if (pendingCellStart != null && now() >= manualCellUntil) {
            pendingCellStart = null
            event("operation_failed", "Мобильная сеть недоступна")
        }
        refreshReserve()
        if (!alive) return
        if (allowSleepProbes && !interactive && rttMode == 0L &&
            intervalMS != VpnTiming.SLEEP_PROBE_MS && timing.slept()) {
            refreshRTT()
        }
        pendingGroupStart?.let { pending ->
            if (networks[pending.kind] != pending.network || (pending.kind == CELLULAR && !cellAllowed())) {
                pendingGroupStart = null
                failedNetwork = activeNetwork
                recover("Сеть ожидающего подключения недоступна")
            } else if (groupProber?.isBusy() != true) {
                startGroup(pending.kind, pending.network, pending.index, pending.reason)
            }
            return
        }
        if (!cellAllowed()) {
            pendingCellStart = null
            if (!budgetReported) { budgetReported = true; event("budget_blocked", "Общий лимит LTE исчерпан. Доступен только Wi-Fi. ${budget?.snapshot()}") }
            if (!isBond && activeKind == CELLULAR) { recover("Лимит LTE исчерпан"); return }
        }
        val time = now()
        if (config.optBoolean("probe_exit_ip") && timing.checkExit(interactive, nextExitCheckAt) && client?.isConnected() == true) {
            client?.checkExitIP()
            nextExitCheckAt = time + 300_000L
        }
        if (demuxRuntime != null) { refreshDemuxNetworks(); refreshRelayStatus(); return }
        if (isBond) {
            if (client?.isConnected() != true && time-lastAttemptAt>5000) {
                lastAttemptAt=time
                val network=networks[WIFI] ?: networks[CELLULAR]?.takeIf { cellAllowed() && client?.bondCellAllowed()!=false }
                if (network != null) try {
                    event("reconnecting", "Общая сессия завершена; старые потоки закрыты")
                    finishExitEcho("VPN-выход переподключён")
                    client?.restartBond(if(network==networks[WIFI]) "wifi" else "cell",binder(network)); bondNetworks.clear(); bondRetry.clear()
                } catch(e:Exception) { event("operation_failed", e.message ?: "Reconnect failed") }
            }
            refreshBondPaths()
            return
        }
        if (!automatic) return
        if(vlessGroup?.exhausted(time)==true && networks.any{(kind,n)->n!=activeNetwork && (kind!=CELLULAR || cellAllowed()) && (retryAt[n]?:0L)<=time}){
            recover("Все серверы группы недоступны в текущей сети");return
        }
        mixedGroup?.check(time,client?.isConnected()==true,timing.silence(),intervalMS)?.let { rotateGroup(it) }
        checkGroupHealth(time)
        if (vlessGroup==null && !isAWG && timing.needsReconnect(client?.isConnected() == true, intervalMS)) {
            reconnectRequired = true
            failedNetwork = activeNetwork
            recover("Нет рабочего транспортного соединения")
            return
        }
        if (
            activeNetwork in networks.values &&
                timing.verifiedAt > lastAttemptAt &&
                timing.silence() < maxOf(150L, intervalMS * 2)
        ) {
            failedNetwork = null
            if (time - lastSwitchAt > 30000)
                activeNetwork?.let {
                    failures.remove(it)
                    retryAt.remove(it)
                }
        }
        if (vlessGroup==null && (!isAWG || awgPingSeen) && policy.isStalled(timing.silence(), smoothedRTT, intervalMS)) {
            recover("Нет ответов сервера: ${timing.silence()} мс")
        } else if (failedNetwork != null) {
            recover("Текущий путь недоступен")
        }
        if (isAWG || isVLESS) {
            // VLESS reconnects; AWG rebinds. Neither uses QUIC standby paths.
            // A second socket to the same AWG peer would move its return endpoint.
            // Prefer a validated Wi-Fi only after dwell; no standby AWG traffic.
            val wifi = networks[WIFI]
            if (wifi != null && wifi in validated && wifi != activeNetwork && candidateAllowed(WIFI, wifi)) {
                readySince.putIfAbsent(wifi, time)
                if ((retryAt[wifi] ?: 0L) <= time && policy.canPreferWifi(time - (readySince[wifi] ?: time), time - lastSwitchAt))
                    try { migrate(WIFI, wifi, "Wi-Fi устойчиво доступен") }
                    catch (e: Exception) { penalize(wifi); event("auto_migration_failed", e.message ?: "Standalone network switch failed") }
            }
            return
        }
        if (!alive || time < nextProbeAt) return
        val reserve =
            networks.entries.firstOrNull {
                it.value != activeNetwork && candidateAllowed(it.key, it.value) && (retryAt[it.value] ?: 0L) <= time
            } ?: return
        nextProbeAt = time + if (interactive) 1500L else 25_000L
        try {
            client?.preparePath(key(reserve.value), binder(reserve.value)) ?: return
            preparedNetwork = reserve.value
            preparedAt = now()
            readySince.putIfAbsent(reserve.value, now())
            if (
                activeKind == CELLULAR &&
                    reserve.key == WIFI &&
                    reserve.value in validated &&
                    policy.canPreferWifi(
                        now() - (readySince[reserve.value] ?: now()),
                        now() - lastSwitchAt,
                    ) &&
                    standbyRTT < maxOf(150.0, smoothedRTT * 1.25)
            ) {
                migrate(WIFI, reserve.value, "Wi-Fi устойчиво отвечает")
            } else if (
                smoothedRTT > 600.0 &&
                    standbyRTT * 2 < smoothedRTT &&
                    now() - lastSwitchAt > 8000 &&
                    now() - (readySince[reserve.value] ?: now()) > 3000
            ) {
                recover("У резервного пути устойчиво меньше задержка")
            }
        } catch (e: Exception) {
            preparedNetwork = null
            penalize(reserve.value)
            event("standby_unavailable", "${label(reserve.key)}: ${e.message}")
        }
    }

    private fun watch(kind: Int) {
        val callback =
            object : ConnectivityManager.NetworkCallback() {
                override fun onAvailable(network: Network) = submit {
                    networks[kind] = network
                    if (kind == CELLULAR) {
                        val pending = pendingCellStart
                        pendingCellStart = null
                        pending?.invoke()
                    }
                    availability(network, kind, true)
                    event("network_available", "${label(kind)} $network")
                    if(isBond) refreshBondPaths()
                }

                override fun onCapabilitiesChanged(network: Network, caps: NetworkCapabilities) =
                    submit {
                        if (caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED)) unmetered.add(network) else unmetered.remove(network)
                        refreshReserve()
                        val ready = caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED)
                        validation(network, kind, ready)
                        val newlyReady =
                            if (ready) validated.add(network)
                            else {
                                validated.remove(network)
                                readySince.remove(network)
                                false
                            }
                        if (newlyReady) event("network_validated", label(kind))
                        if (alive && newlyReady) nextProbeAt = 0
                    }

                override fun onLosing(network: Network, maxMsToLive: Int) = submit {
                    if (
                        network == activeNetwork &&
                            preparedNetwork != null &&
                            now() - preparedAt < 3000
                    ) {
                        recover("Android сообщает о скорой потере сети")
                    }
                }

                override fun onLost(network: Network) = submit {
                    if (networks[kind] == network) networks.remove(kind)
                    availability(network, kind, false)
                    validated.remove(network)
                    unmetered.remove(network)
                    readySince.remove(network)
                    retryAt.remove(network)
                    failures.remove(network)
                    if (preparedNetwork == network) preparedNetwork = null
                    client?.invalidatePath(key(network))
                    event("network_lost", "${label(kind)} $network")
                    if (demuxRuntime != null) refreshDemuxNetworks()
                    if (isBond && demuxRuntime == null) {
                        client?.dropBondPath(if(kind==WIFI) "wifi" else "cell")
                        bondNetworks.remove(kind); bondRetry.remove(kind)
                        refreshBondPaths()
                    }
                    if (activeNetwork == network && !isBond) {
                        retryAt.clear()
                        failedNetwork = network
                        recover("Текущая сеть потеряна")
                    }
                }

                override fun onUnavailable() = submit { event("network_unavailable", label(kind)) }
            }
        try {
            cm.registerNetworkCallback(
                NetworkRequest.Builder()
                    .addTransportType(kind)
                    .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
                    .build(),
                callback,
            )
            callbacks.add(callback)
        } catch (e: Exception) {
            event("network_request_failed", e.message ?: e.toString())
        }
    }

    fun stop() = submit {
        stopInternal()
        event("stopped", "Опыт остановлен")
    }

    private fun stopInternal() {
        pendingGroupStart = null
        resetGroupChecks()
        epoch++
        finishExitEcho("VPN-выход остановлен")
        bondNetworks.clear(); bondRetry.clear()
        awgPingSeen = false
        alive = false
        reconnectRequired = false
        timing.screen(true)
        activeNetwork = null
        failedNetwork = null
        preparedNetwork = null
        readySince.clear()
        retryAt.clear()
        failures.clear()
        lastAttemptAt = 0
        nextProbeAt = 0
        if (mixedGroup != null) {
            if (closed) mixedGroup.close() else mixedGroup.stop()
        } else client?.let { detached?.invoke(it) }
        val runtime=demuxRuntime;demuxRuntime=null
        if(runtime!=null) runtime.stop() else client?.stop()
        runtimeNetworks.clear();runtimeGenerations.clear();relayAddresses.clear();relayDNSRetry.clear();if(isRelay)VlessRelayStatus.clear()
        client = null
        manualCellUntil = 0L
        pendingCellStart = null
        cellRequest?.let { try { cm.unregisterNetworkCallback(it) } catch (_: IllegalArgumentException) {} }
        cellRequest = null
    }

    override fun close() {
        synchronized(worker) {
            if (closed) return
            closed = true
            groupProber?.close()
            researchSubscription?.close();researchSubscription=null
            service?.let {
                it.unregisterReceiver(rttReceiver)
                VpnRttSettings.preferences(it).unregisterOnSharedPreferenceChangeListener(rttListener)
                VpnReserveSettings.preferences(it).unregisterOnSharedPreferenceChangeListener(reserveListener)
            }
            callbacks.forEach { callback ->
                try { cm.unregisterNetworkCallback(callback) } catch (_: IllegalArgumentException) { }
            }
            worker.execute { stopInternal() }
            worker.shutdown()
        }
    }

    private fun binder(network: Network, allowed: () -> Boolean = { true }): SocketBinder {
        val raw =
        object : SocketBinder {
            override fun bind(fd: Long) {
                check(allowed()) { "Проверка отменена" }
                check(service?.protect(fd.toInt()) ?: (attached != null)) { "Cannot protect tunnel socket" }
                ParcelFileDescriptor.fromFd(fd.toInt()).use {
                    network.bindSocket(it.fileDescriptor)
                }
            }
        }

        if (budget == null) return raw
        val caps = cm.getNetworkCapabilities(network)
        val kind = when {
            caps?.hasTransport(CELLULAR) == true -> "cell"
            caps?.hasTransport(WIFI) == true -> "wifi"
            else -> error("Физическая сеть недоступна")
        }
        return budget.bind(raw, kind)
    }

    companion object {
        const val WIFI = NetworkCapabilities.TRANSPORT_WIFI
        const val CELLULAR = NetworkCapabilities.TRANSPORT_CELLULAR

        fun label(kind: Int) = if (kind == WIFI) "Wi-Fi" else "LTE/Cellular"
    }
}
